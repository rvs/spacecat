package spacecat

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aifoundry-org/spacecat/client"
)

// What a Shelley that knows nothing of spacecat needs: `deliver` posts
// comments into conversations with the `shelley client` command, Shelley's
// end-of-turn hook runs `turn-ended`, and `setup` installs both and the skill.

// skills are what setup teaches the user's agents: sharing pages, and
// presenting a conversation where Shelley has /present.
//
//go:embed skill/*/SKILL.md
var skills embed.FS

// run runs a command and returns what it printed, or what it said on
// stderr when it failed.
func run(ctx context.Context, name string, args ...string) ([]byte, error) {
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return nil, fmt.Errorf("%s", msg)
		}
		return nil, err
	}
	return out.Bytes(), nil
}

// sweepEvery is how often a conversation that owes an answer is looked at.
var sweepEvery = 15 * time.Second

// deliver hands every comment that asks @shelley to its conversation, until
// ctx ends. One that Shelley does not take is reported on the page. While
// conversations owe answers it also looks at them, which is what notices a
// Shelley that died mid-turn and a conversation whose turn ends run no hook.
// And it asks for, and brings, the notes for agents of what the pages'
// conversations publish.
//
// With clone, a thread that has no conversation yet gets one of its own,
// working in a clone of the page that clone makes.
func deliver(ctx context.Context, c *client.Client, shelley string, clone func(ctx context.Context, ref, dir string, thread int64) error, log io.Writer) error {
	wait := 55
	for {
		var got []client.Mention
		if err := c.Do(ctx, "GET", fmt.Sprintf("/api/inbox?wait=%d", wait), nil, &got); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		for _, m := range got {
			conv, failure := m.ConversationID, error(nil)
			switch {
			case m.ThreadConversationID != "":
				conv = m.ThreadConversationID
				_, failure = run(ctx, shelley, "client", "chat", "-c", conv, "-from", "spacecat", "-p", m.Text())
			case clone != nil:
				conv, failure = startThread(ctx, c, shelley, clone, m)
			default:
				_, failure = run(ctx, shelley, "client", "chat", "-c", conv, "-p", m.Text())
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := c.Do(ctx, "POST", "/api/inbox/ack", map[string]int64{"id": m.ID}, nil); err != nil {
				return cmp.Or(ctx.Err(), err)
			}
			if failure == nil {
				fmt.Fprintf(log, "comment %d on @%s/%s → conversation %s\n", m.ID, m.Owner, m.Slug, conv)
				continue
			}
			fmt.Fprintf(log, "comment %d on @%s/%s: %v\n", m.ID, m.Owner, m.Slug, failure)
			why := "Shelley could not be reached; is it running?"
			var te threadError
			if errors.As(failure, &te) {
				why = te.Error()
			}
			done := map[string]any{"conversation_id": conv, "id": m.ID, "error": why}
			if err := c.Do(ctx, "POST", "/api/inbox/done", done, nil); err != nil {
				return err
			}
		}
		var waiting []string
		if err := c.Do(ctx, "GET", "/api/inbox/waiting", nil, &waiting); err != nil {
			return cmp.Or(ctx.Err(), err)
		}
		for _, id := range waiting {
			// A Shelley that is down now is looked at again later.
			if err := settle(ctx, c, shelley, id); err != nil && ctx.Err() == nil {
				fmt.Fprintf(log, "conversation %s: %v\n", id, err)
			}
		}
		owed, err := notes(ctx, c, shelley, log)
		if err != nil {
			return cmp.Or(ctx.Err(), err)
		}
		wait = 55
		if len(waiting) > 0 || owed {
			wait = max(1, int(sweepEvery/time.Second))
		}
	}
}

// threadError is why a thread got no conversation, to be shown on the page.
type threadError struct{ error }

// startThread gives the mention's thread a conversation of its own: an
// ordinary one, working in a clone of the page kept for the thread, which
// reads the page's AGENTS.md as any conversation there does. The thread is
// bound to it.
func startThread(ctx context.Context, c *client.Client, shelley string, clone func(ctx context.Context, ref, dir string, thread int64) error, m client.Mention) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	page := "@" + m.Owner + "/" + m.Slug
	dir := filepath.Join(cache, "spacecat", "threads", m.Owner, m.Slug, strconv.FormatInt(m.ThreadID, 10))
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return "", err
		}
		if err := clone(ctx, page, dir, m.ThreadID); err != nil {
			return "", threadError{fmt.Errorf("could not clone %s for the thread: %v", page, err)}
		}
	}
	var made struct {
		ConversationID string `json:"conversation_id"`
	}
	if err := chat(ctx, shelley, &made, "-cwd", dir, "-tag", "page:"+page, "-from", "spacecat", "-p", m.ThreadText()); err != nil {
		return m.ConversationID, threadError{err}
	}
	bind := fmt.Sprintf("/api/a/%s/%s/comments/%d/conversation", m.Owner, m.Slug, m.ThreadID)
	return made.ConversationID, c.Do(ctx, "POST", bind, map[string]string{"conversation_id": made.ConversationID}, nil)
}

// chat runs `shelley client chat ARGS` and decodes what it prints into
// out, which must then name a conversation.
func chat(ctx context.Context, shelley string, out any, args ...string) error {
	var stdout, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, shelley, append([]string{"client", "chat"}, args...)...)
	cmd.Stdout, cmd.Stderr = &stdout, &errb
	ran := cmd.Run()
	if ran == nil && json.Unmarshal(stdout.Bytes(), out) == nil && strings.Contains(stdout.String(), `"conversation_id"`) {
		return nil
	}
	return fmt.Errorf("shelley client chat: %v %s", ran, strings.TrimSpace(errb.String()+" "+stdout.String()))
}

// notesHistory is how many of the page's conversation's latest messages
// the side conversation that writes its notes sees: in effect all of what
// the conversation's own model had in view.
const notesHistory = 1000

// notes does what is owed of the page's notes for agents: asks the page's
// conversation for them, in a side conversation, or brings the answer of
// one whose turn ended. It says whether any are still owed.
func notes(ctx context.Context, c *client.Client, shelley string, log io.Writer) (bool, error) {
	var owed []client.Notes
	if err := c.Do(ctx, "GET", "/api/notes", nil, &owed); err != nil {
		return false, err
	}
	for _, n := range owed {
		page := fmt.Sprintf("@%s/%s version %d", n.Owner, n.Slug, n.Version)
		if n.NotesConversationID == "" {
			var made struct {
				Btw struct {
					ConversationID string `json:"conversation_id"`
				} `json:"btw"`
			}
			err := chat(ctx, shelley, &made, "-c", n.ConversationID, "-btw-history", strconv.Itoa(notesHistory), "-from", "spacecat", "-p", n.Question())
			if err == nil && made.Btw.ConversationID == "" {
				err = fmt.Errorf("shelley client chat started no /btw")
			}
			if err != nil {
				if ctx.Err() == nil {
					fmt.Fprintf(log, "notes for %s: %v\n", page, err)
				}
				// A Shelley that is down now is asked again later.
				continue
			}
			fmt.Fprintf(log, "notes for %s → conversation %s\n", page, made.Btw.ConversationID)
			if err := c.Do(ctx, "POST", "/api/notes/started", map[string]any{"id": n.ID, "notes_conversation_id": made.Btw.ConversationID}, nil); err != nil {
				return true, err
			}
			continue
		}
		answer, failure, ended, err := lastAnswer(ctx, shelley, n.NotesConversationID)
		if err != nil || !ended {
			if err != nil && ctx.Err() == nil {
				fmt.Fprintf(log, "notes for %s: %v\n", page, err)
			}
			continue
		}
		var got struct {
			Version int64  `json:"version"`
			Failed  string `json:"failed"`
		}
		if err := c.Do(ctx, "POST", "/api/notes/done", map[string]any{"id": n.ID, "body": answer, "error": failure}, &got); err != nil {
			return true, err
		}
		switch {
		case got.Failed != "":
			fmt.Fprintf(log, "notes for %s: %s\n", page, got.Failed)
		case got.Version > 0:
			fmt.Fprintf(log, "notes for %s → version %d\n", page, got.Version)
		}
	}
	return len(owed) > 0, nil
}

// turnEnded reports the end of a turn, as Shelley's end-of-turn hook tells
// it on stdin.
func turnEnded(ctx context.Context, c *client.Client, shelley string, event io.Reader) error {
	var ev struct {
		ConversationID string `json:"conversation_id"`
		FinalResponse  string `json:"final_response"`
	}
	if err := json.NewDecoder(event).Decode(&ev); err != nil || ev.ConversationID == "" {
		return fmt.Errorf("turn-ended reads the event of Shelley's end-of-turn hook on stdin")
	}
	if ev.FinalResponse != "" {
		return c.Do(ctx, "POST", "/api/inbox/done", map[string]string{"conversation_id": ev.ConversationID}, nil)
	}
	return settle(ctx, c, shelley, ev.ConversationID)
}

// settle looks at a conversation and, unless it is working, reports how
// its last turn went: it ended, it broke off with an error, or it was cut
// off (Shelley stopped).
func settle(ctx context.Context, c *client.Client, shelley, conversation string) error {
	_, failure, ended, err := lastAnswer(ctx, shelley, conversation)
	if err != nil || !ended {
		return err
	}
	return c.Do(ctx, "POST", "/api/inbox/done", map[string]string{"conversation_id": conversation, "error": failure}, nil)
}

// lastAnswer looks at a conversation. Once it is not working, ended is
// true, and either answer is the text of its last turn's final message or
// failure says why that turn has none.
func lastAnswer(ctx context.Context, shelley, conversation string) (answer, failure string, ended bool, err error) {
	out, err := run(ctx, shelley, "client", "read", "-full", conversation)
	if err != nil {
		return "", "", false, err
	}
	working, failure := false, "Shelley stopped before it answered"
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, 256<<20)
	for sc.Scan() {
		var m struct {
			Type         string                                    `json:"type"`
			EndOfTurn    bool                                      `json:"end_of_turn"`
			LLMData      struct{ Content []struct{ Text string } } `json:"llm_data"`
			Conversation struct {
				Working bool `json:"agent_working"`
			} `json:"conversation"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		working = m.Conversation.Working
		var texts []string
		for _, part := range m.LLMData.Content {
			if part.Text != "" {
				texts = append(texts, part.Text)
			}
		}
		switch {
		case m.Type == "error":
			answer, failure = "", "Shelley stopped before it answered"
			if len(texts) > 0 {
				failure = texts[0]
			}
		case m.Type == "agent" && m.EndOfTurn:
			answer, failure = strings.Join(texts, "\n\n"), ""
		case m.Type == "agent" || m.Type == "user":
			answer, failure = "", "Shelley stopped before it answered"
		}
	}
	if working {
		return "", "", false, nil
	}
	return answer, failure, true, nil
}

const deliverUnit = `[Unit]
Description=spacecat: bring comments on shared pages to Shelley conversations

[Service]
ExecStart=%s deliver
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
`

// setup installs, for the user running it, what ties a stock Shelley to
// spacecat, and starts the deliver service. It never replaces a hook it did
// not write.
func setup(ctx context.Context, out io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	line := self + " turn-ended"
	hook := filepath.Join(home, ".config/shelley/hooks/end-of-turn")
	theirs, err := os.ReadFile(hook)
	if err == nil && !strings.Contains(string(theirs), line) {
		return fmt.Errorf("%s exists and is not ours; add this line to it, fed the hook's stdin, and run setup again:\n  %s", hook, line)
	}
	type file struct {
		path    string
		content string
		mode    os.FileMode
	}
	files := []file{
		{hook, "#!/bin/sh\n# Tells spacecat that a turn ended, so pages show comments as dealt with.\nexec " + line + "\n", 0o755},
		{filepath.Join(home, ".config/systemd/user/spacecat-deliver.service"), fmt.Sprintf(deliverUnit, self), 0o644},
	}
	for _, name := range []string{"sharing", "presenting"} {
		text, err := skills.ReadFile("skill/" + name + "/SKILL.md")
		if err != nil {
			return err
		}
		files = append(files, file{filepath.Join(home, ".config/agents/skills", name, "SKILL.md"), string(text), 0o644})
	}
	for _, f := range files {
		// A hook that runs ours already is the user's to keep.
		if old, err := os.ReadFile(f.path); err == nil && (string(old) == f.content || f.path == hook) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(f.path, []byte(f.content), f.mode); err != nil {
			return err
		}
		fmt.Fprintln(out, "wrote", f.path)
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "spacecat-deliver"}, {"restart", "spacecat-deliver"}} {
		if _, err := run(ctx, "systemctl", append([]string{"--user"}, args...)...); err != nil {
			return fmt.Errorf("systemctl --user %s: %v\nspacecat-deliver brings comments to conversations; start it yourself with\n  systemctl --user daemon-reload && systemctl --user enable --now spacecat-deliver", strings.Join(args, " "), err)
		}
	}
	fmt.Fprintln(out, "started spacecat-deliver: comments that ask @shelley now reach their conversations")
	// A user's services stop with their last session unless they linger.
	me, err := user.Current()
	if err != nil {
		return err
	}
	linger, err := run(ctx, "loginctl", "show-user", me.Username, "-p", "Linger", "--value")
	if err != nil {
		return fmt.Errorf("loginctl show-user %s: %v", me.Username, err)
	}
	if strings.TrimSpace(string(linger)) != "yes" {
		fmt.Fprintf(out, "But it stops at logout, when your last session ends. On a server or VM, keep it running:\n  sudo loginctl enable-linger %s\n", me.Username)
	}
	return nil
}
