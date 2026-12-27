package spacecat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aifoundry-org/spacecat/client"
	"github.com/aifoundry-org/spacecat/sharedb"
)

// The notes for agents, AGENTS.md: when the page's conversation publishes
// a version, `spacecat deliver` asks it, in a side conversation that sees
// it as it stood then, for notes for whoever works on the page next, and
// brings the answer as the next version. Asking anew drops what is still
// owed for the versions before.

func askNotes(ctx context.Context, q *sharedb.Queries, artifact, version int64) error {
	if err := q.SupersedeNotes(ctx, sharedb.SupersedeNotesParams{ArtifactID: artifact, Version: version}); err != nil {
		return err
	}
	return q.AskNotes(ctx, sharedb.AskNotesParams{ArtifactID: artifact, Version: version})
}

// notesWanted says whether the owner has notes nobody has asked for yet.
func (s *Server) notesWanted(ctx context.Context, owner string) (bool, error) {
	rows, err := s.store.q.ListNotes(ctx, owner)
	for _, n := range rows {
		if n.ConversationID == "" {
			return true, err
		}
	}
	return false, err
}

// handleNotes lists the notes the caller's Shelley owes, with what the
// page's AGENTS.md said at the version they are for.
func (s *Server) handleNotes(w http.ResponseWriter, r *http.Request) error {
	v := viewerOf(r)
	if !v.Agent {
		return errf(403, "forbidden", "Notes are for the owner's Shelley.")
	}
	ctx := r.Context()
	rows, err := s.store.q.ListNotes(ctx, v.Name)
	if err != nil {
		return err
	}
	out := []client.Notes{}
	for _, n := range rows {
		a := sharedb.Artifact{ID: n.ArtifactID, Owner: n.Owner, Slug: n.Slug}
		files, err := s.filesAt(ctx, a, n.Version)
		if err != nil {
			return err
		}
		out = append(out, client.Notes{
			ID: n.ID, Owner: n.Owner, Slug: n.Slug, Title: n.Title, Version: n.Version,
			URL: s.BaseURL() + "/@" + n.Owner + "/" + n.Slug, ConversationID: n.PageConversationID,
			NotesConversationID: n.ConversationID, Brief: string(files[briefFile]),
		})
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) filesAt(ctx context.Context, a sharedb.Artifact, n int64) (map[string][]byte, error) {
	at, err := s.version(ctx, a, strconv.FormatInt(n, 10))
	if err != nil {
		return nil, err
	}
	return s.store.repo(a).contents(ctx, at.Commit)
}

// notesOf decodes the request into req and returns the caller's notes
// its id names.
func (s *Server) notesOf(r *http.Request, req interface{ id() int64 }) (sharedb.Note, error) {
	v := viewerOf(r)
	if !v.Agent {
		return sharedb.Note{}, errf(403, "forbidden", "Notes are for the owner's Shelley.")
	}
	if err := json.NewDecoder(r.Body).Decode(req); err != nil {
		return sharedb.Note{}, errf(400, "bad_request", "%v", err)
	}
	n, err := s.store.q.GetNotes(r.Context(), sharedb.GetNotesParams{ID: req.id(), Owner: v.Name})
	if errors.Is(err, sql.ErrNoRows) {
		return n, errNotFound
	}
	return n, err
}

type notesRef struct {
	ID int64 `json:"id"`
}

func (n notesRef) id() int64 { return n.ID }

// handleNotesStarted records the side conversation that writes the notes.
func (s *Server) handleNotesStarted(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		notesRef
		ConversationID string `json:"notes_conversation_id"`
	}
	n, err := s.notesOf(r, &req)
	if err != nil {
		return err
	}
	if req.ConversationID == "" {
		return errf(400, "bad_request", "Name the notes_conversation_id.")
	}
	if err := s.store.q.StartNotes(r.Context(), sharedb.StartNotesParams{ConversationID: req.ConversationID, ID: n.ID}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// notesRefusal is why an answer cannot be the page's AGENTS.md as it
// stands, or "". The question asks for a file that starts with its title.
func notesRefusal(body string) string {
	text := strings.TrimSpace(body)
	if text == "" {
		return "The side conversation answered nothing."
	}
	if !strings.HasPrefix(text, "# ") {
		first, _, _ := strings.Cut(text, "\n")
		return fmt.Sprintf("The side conversation's answer is not the file: it should start with a “# ” title, and starts “%s”.", first)
	}
	return ""
}

// handleNotesDone brings the side conversation's answer, which becomes
// AGENTS.md in the next version, or why there is none, which the page
// shows. Notes no longer owed, or whose AGENTS.md someone changed since
// their version, are dropped. It answers the version made (0 for none)
// and why the answer was refused.
func (s *Server) handleNotesDone(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		notesRef
		Body  string `json:"body"`
		Error string `json:"error"`
	}
	n, err := s.notesOf(r, &req)
	if err != nil {
		return err
	}
	failed := req.Error
	if failed == "" {
		failed = notesRefusal(req.Body)
	}
	ctx, v := r.Context(), viewerOf(r)
	var version int64
	err = s.store.tx(ctx, func(q *sharedb.Queries, _ *sql.Tx) error {
		again, err := q.GetNotes(ctx, sharedb.GetNotesParams{ID: n.ID, Owner: v.Name})
		if err != nil || again.Done {
			return err
		}
		if err := q.FinishNotes(ctx, sharedb.FinishNotesParams{Failed: failed, ID: n.ID}); err != nil || failed != "" {
			return err
		}
		a, err := q.GetArtifactByID(ctx, n.ArtifactID)
		if err != nil {
			return err
		}
		latest, err := s.latest(ctx, a)
		if err != nil {
			return err
		}
		then, err := s.filesAt(ctx, a, n.Version)
		if err != nil {
			return err
		}
		files, err := s.store.repo(a).contents(ctx, latest.Commit)
		if err != nil {
			return err
		}
		if string(files[briefFile]) != string(then[briefFile]) {
			failed = fmt.Sprintf("AGENTS.md was changed since v%d, by v%d at the latest; these notes were dropped, not to overwrite it.", n.Version, latest.Number)
			return q.FinishNotes(ctx, sharedb.FinishNotesParams{Failed: failed, ID: n.ID})
		}
		files[briefFile] = []byte(req.Body)
		commit, err := s.store.repo(a).propose(ctx, latest.Commit, files, meta{a.Title, a.Description, a.Base}, v, fmt.Sprintf("Notes for agents, on version %d", n.Version), origin{}, time.Now())
		if err != nil {
			return err
		}
		version, err = s.accept(ctx, q, &a, v, latest, commit)
		var e *apiError
		if errors.As(err, &e) && e.Code == "unchanged" {
			return nil
		}
		if err != nil {
			return err
		}
		// The notes are the page's conversation's own: they count as read
		// by it, if it had read what they were added to.
		o := v
		o.Conversation = a.ConversationID
		if hasRead(ctx, q, a, o, latest) != nil {
			return nil
		}
		return q.SetSeen(ctx, sharedb.SetSeenParams{ArtifactID: a.ID, Principal: v.Name, Conversation: a.ConversationID, Version: version})
	})
	if err != nil {
		return err
	}
	s.notify(artifactKey(n.ArtifactID))
	writeJSON(w, 200, map[string]any{"version": version, "failed": failed})
	return nil
}

// notesStale names the versions that came after AGENTS.md last changed in
// vs, the page's versions: what the notes may not know of. Versions whose
// notes are still being written are not counted. "" if there are none, or
// the newest version has no AGENTS.md.
func (s *Server) notesStale(ctx context.Context, a sharedb.Artifact, vs []version) (string, error) {
	if len(vs) == 0 {
		return "", nil
	}
	repo := s.store.repo(a)
	if _, ok, err := repo.file(ctx, vs[len(vs)-1].Commit, briefFile); err != nil || !ok {
		return "", err
	}
	out, err := repo.git(ctx, nil, nil, "log", "--first-parent", "-1", "--format=%H", vs[len(vs)-1].Commit, "--", briefFile)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(vs, func(v version) bool { return v.Commit == strings.TrimSpace(string(out)) })
	if i < 0 {
		return "", fmt.Errorf("@%s/%s: AGENTS.md last changed in %q, not a version", a.Owner, a.Slug, out)
	}
	written, from := vs[i].Number, vs[i].Number
	n, err := s.store.q.LatestNotes(ctx, a.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err == nil && !n.Done {
		from = max(from, n.Version)
	}
	var since []string
	for _, v := range vs[from:] {
		by := "@" + v.Author
		if v.Thread != 0 {
			by = fmt.Sprintf("thread %d, asked by @%s", v.Thread, v.AskedBy)
		}
		since = append(since, fmt.Sprintf("v%d (%s): %s", v.Number, by, v.Message))
	}
	if len(since) == 0 {
		return "", nil
	}
	return fmt.Sprintf("The notes for agents were last changed in v%d; since then: %s.", written, strings.Join(since, "; ")), nil
}
