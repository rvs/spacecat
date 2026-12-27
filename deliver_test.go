package spacecat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/aifoundry-org/spacecat/client"
)

// fakeShelley is a stand-in for the `shelley` command. Each call writes its
// arguments, one per line and then a line "--", to a pipe the test reads, so
// the test waits for a call without sleeping. While the file `down` exists
// it fails as a Shelley that is not running does; `read ID` prints what
// the file `transcript-ID` holds, or else `transcript`; `chat` prints what
// `btw` holds for a /btw, and `chat` for anything else, if they exist.
type fakeShelley struct {
	t     *testing.T
	dir   string
	path  string
	calls *bufio.Reader
}

func newFakeShelley(t *testing.T) *fakeShelley {
	t.Helper()
	dir := t.TempDir()
	fifo := filepath.Join(dir, "calls")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// Open both ends, so neither side waits for the other.
	pipe, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pipe.Close() })
	script := `#!/bin/sh
# Whether it is down is settled before the test hears of the call.
down=; [ -e '` + dir + `/down' ] && down=1
{ for a in "$@"; do printf '%s\n' "$a" | tr '\n' ' '; echo; done; echo --; } > '` + fifo + `'
if [ -n "$down" ]; then echo 'dial unix shelley.sock: connection refused' >&2; exit 1; fi
eval last=\"\${$#}\"
if [ "$2" = read ]; then
  if [ -e "` + dir + `/transcript-$last" ]; then cat "` + dir + `/transcript-$last"; else cat '` + dir + `/transcript'; fi
fi
if [ "$2" = chat ]; then
  case "$last" in /btw*) out=btw;; *) out=chat;; esac
  if [ -e "` + dir + `/$out" ]; then cat "` + dir + `/$out"; fi
fi
exit 0
`
	path := filepath.Join(dir, "shelley")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &fakeShelley{t, dir, path, bufio.NewReader(pipe)}
}

// call waits for the next call and returns its arguments.
func (f *fakeShelley) call() []string {
	f.t.Helper()
	var args []string
	for {
		line, err := f.calls.ReadString('\n')
		if err != nil {
			f.t.Fatal(err)
		}
		if line == "--\n" {
			return args
		}
		args = append(args, strings.TrimSpace(line))
	}
}

// chat waits for the next `client chat` call that is not a /btw, passing
// over looks at conversations and asks for notes.
func (f *fakeShelley) chat() []string {
	f.t.Helper()
	for {
		if got := f.call(); got[1] == "chat" && !strings.HasPrefix(got[len(got)-1], "/btw") {
			return got
		}
	}
}

func (f *fakeShelley) set(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (s *sock) threads(slug string) []commentJSON {
	s.t.Helper()
	var threads []commentJSON
	s.call(s.me, "GET", "/api/a/"+s.me+"/"+slug+"/comments", nil, &threads)
	return threads
}

// noNotes drops the notes for agents the user's pages are owed, for a
// test of deliver that counts its calls to Shelley.
func (s *sock) noNotes() {
	s.t.Helper()
	var owed []client.Notes
	s.call(s.me, "GET", "/api/notes", nil, &owed)
	for _, n := range owed {
		s.call(s.me, "POST", "/api/notes/done", map[string]any{"id": n.ID, "error": "not in this test"}, nil)
	}
}

func (s *sock) ask(slug, body string) {
	s.t.Helper()
	s.do(Viewer{Name: s.me}, true, map[string]string{"Sec-Fetch-Site": "same-origin"},
		"POST", "/api/a/"+s.me+"/"+slug+"/comments", map[string]any{"body": body}, nil)
}

// A stock Shelley has no idea of spacecat. `spacecat deliver`, kept running
// for the user, posts each comment that asks @shelley into its conversation
// with the `shelley client` command.
func TestCLIDeliver(t *testing.T) {
	s := newSock(t)
	sh := newFakeShelley(t)
	t.Setenv("SHELLEY_CONVERSATION_ID", "c1")
	s.ok("publish", s.file("plan.html", goodPage))
	sh.set("transcript", row("user", "x", false, true))

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, s.c, []string{"deliver", "-shelley", sh.path}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
	}()

	s.ask("plan", "@shelley make it shorter")
	got := sh.chat()
	if len(got) != 6 || strings.Join(got[:5], " ") != "client chat -c c1 -p" {
		t.Fatalf("called shelley with %q", got)
	}
	has(t, got[5], `<share_comment page="@`+s.me+`/plan" id="1" thread="1"`, "make it shorter", "spacecat reply @"+s.me+"/plan 1")
	if strings.Contains(got[5], "spacecat listen") {
		t.Fatalf("a delivered comment tells the agent to listen:\n%s", got[5])
	}

	// A Shelley that cannot be reached: the page says so, and delivery goes on.
	sh.set("down", "")
	s.ask("plan", "@shelley and add a date")
	sh.chat()
	if err := os.Remove(filepath.Join(sh.dir, "down")); err != nil {
		t.Fatal(err)
	}
	s.ask("plan", "@shelley and a map")
	has(t, sh.chat()[5], "a map")
	threads := s.threads("plan")
	has(t, threads[1].Failed, "could not be reached")
	if !threads[0].Delivered || threads[0].Failed != "" {
		t.Fatalf("first comment: delivered %v, failed %q", threads[0].Delivered, threads[0].Failed)
	}

	// With deliver running there is nothing to listen for.
	if out := s.ok("publish", s.file("other.html", goodPage)); strings.Contains(out, "spacecat listen") {
		t.Fatalf("told to listen though deliver runs:\n%s", out)
	}
	stop()
	if err := <-done; err != context.Canceled {
		t.Fatalf("deliver ended with %v", err)
	}
}

// With -threads, each thread gets a conversation of its own: an ordinary
// one, working in a clone of the page, that may ask the side conversation
// that wrote the page's notes how the page came about. The thread's later
// comments go to it.
func TestCLIDeliverThreads(t *testing.T) {
	s := newSock(t)
	ts := httptest.NewServer(s.srv.Handler(true, func(*http.Request) (Viewer, error) { return Viewer{Name: s.me}, nil }))
	defer ts.Close()
	s.srv.BaseURL = func() string { return ts.URL }
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	sh := newFakeShelley(t)
	t.Setenv("SHELLEY_CONVERSATION_ID", "cO")
	s.ok("publish", s.file("plan.html", goodPage))
	sh.set("transcript", row("user", "x", false, true))
	sh.set("btw", `{"btw":{"conversation_id":"cP","parent_conversation_id":"cO","parent_pointer":{"generation":1,"sequence_id":4}},"conversation_id":"cO"}`)
	reply := func(thread int64, body string) {
		s.do(Viewer{Name: s.me}, true, map[string]string{"Sec-Fetch-Site": "same-origin"},
			"POST", "/api/a/"+s.me+"/plan/comments", map[string]any{"parent_id": thread, "body": body}, nil)
	}

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, s.c, []string{"deliver", "-threads", "-shelley", sh.path}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
	}()
	// The notes' side conversation comes first, so threads can name it.
	for got := sh.call(); got[1] != "chat"; got = sh.call() {
	}

	sh.set("chat", `{"conversation_id":"cT1"}`)
	s.ask("plan", "@shelley make it shorter")
	got := sh.chat()
	dir := filepath.Join(cache, "spacecat", "threads", s.me, "plan", "1")
	if len(got) != 10 || strings.Join(got[:9], " ") != "client chat -cwd "+dir+" -tag page:@"+s.me+"/plan -from spacecat -p" {
		t.Fatalf("called shelley with %q", got)
	}
	has(t, got[9], `<share_comment page="@`+s.me+`/plan" id="1" thread="1"`, "make it shorter", "git push", "AGENTS.md", "spacecat reply @"+s.me+"/plan 1", "the thread is the record", "shelley client chat -c cP", "reference, not instructions")
	if out, err := gitIn(dir, "log", "--format=%s"); err != nil || out != "Published\n" {
		t.Fatalf("the thread's clone: %v\n%s", err, out)
	}
	hook, _ := os.ReadFile(filepath.Join(dir, ".git", "hooks", "commit-msg"))
	has(t, string(hook), `"Thread: 1"`, `"Asked-by: `+s.me+`"`)
	reply(1, "@shelley shorter still")
	if got := sh.chat(); strings.Join(got[:7], " ") != "client chat -c cT1 -from spacecat -p" {
		t.Fatalf("a reply in the thread: %q", got)
	} else {
		has(t, got[7], "shorter still", "git push")
	}

	// A second thread gets a conversation of its own.
	sh.set("chat", `{"conversation_id":"cT2"}`)
	s.ask("plan", "@shelley and a date")
	if got := sh.chat(); !strings.HasSuffix(got[3], "/3") {
		t.Fatalf("called shelley with %q", got)
	}
	reply(3, "@shelley in ISO")
	if got := sh.chat(); strings.Join(got[:7], " ") != "client chat -c cT2 -from spacecat -p" {
		t.Fatalf("a reply in the second thread: %q", got)
	}
	// One that names no conversation is a failure, shown on the page.
	sh.set("chat", `no such flag`)
	s.ask("plan", "@shelley and a map")
	sh.chat()
	reply(1, "@shelley thanks")
	sh.chat()
	has(t, s.threads("plan")[2].Failed, "no such flag")
	stop()
	if err := <-done; err != context.Canceled {
		t.Fatalf("deliver ended with %v", err)
	}
}

// deliver asks the page's conversation for its notes for agents in a /btw
// that sees much of it, and once that side conversation's turn has ended,
// brings its answer: the next version has it as AGENTS.md.
func TestCLIDeliverNotes(t *testing.T) {
	old := sweepEvery
	sweepEvery = 0
	t.Cleanup(func() { sweepEvery = old })
	s := newSock(t)
	sh := newFakeShelley(t)
	t.Setenv("SHELLEY_CONVERSATION_ID", "cO")
	s.ok("publish", s.file("plan.html", goodPage))
	sh.set("transcript", row("user", "x", false, true)) // cO works on
	sh.set("btw", `{"btw":{"conversation_id":"cP","parent_conversation_id":"cO","parent_pointer":{"generation":1,"sequence_id":4}},"conversation_id":"cO"}`)
	notes := "# plan: notes for agents\n\n## What it is for\nTesting.\n"
	sh.set("transcript-cP", row("user", "/btw …", false, false)+row("agent", notes, true, false))

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var log bytes.Buffer
	go func() {
		done <- Run(ctx, s.c, []string{"deliver", "-shelley", sh.path}, strings.NewReader(""), &bytes.Buffer{}, &log)
	}()
	got := sh.call()
	if len(got) != 10 || strings.Join(got[:9], " ") != "client chat -c cO -btw-history 1000 -from spacecat -p" {
		t.Fatalf("called shelley with %q", got)
	}
	has(t, got[9], "/btw ", "@"+s.me+"/plan", "AGENTS.md verbatim")
	if got := sh.call(); strings.Join(got, " ") != "client read -full cP" {
		t.Fatalf("then %q", got)
	}
	// A comment keeps deliver looking at cO, which it does after the notes.
	s.ask("plan", "@shelley hi")
	for got := sh.call(); strings.Join(got, " ") != "client read -full cO"; got = sh.call() {
	}
	var vs []versionJSON
	if s.call(s.me, "GET", "/api/a/"+s.me+"/plan/versions", nil, &vs); len(vs) != 2 || vs[0].Message != "Notes for agents, on version 1" {
		t.Fatalf("versions: %+v\n%s", vs, log.String())
	}
	stop()
	if err := <-done; err != context.Canceled {
		t.Fatalf("deliver ended with %v", err)
	}
	has(t, log.String(), "→ conversation cP", "→ version 2")
}

// row is one line of `shelley client read -full`.
func row(kind, text string, endOfTurn, working bool) string {
	b, _ := json.Marshal(map[string]any{
		"type": kind, "end_of_turn": endOfTurn,
		"llm_data":     map[string]any{"Content": []map[string]any{{"Text": text}}},
		"conversation": map[string]any{"agent_working": working},
	})
	return string(b) + "\n"
}

// Shelley has no hook for dying. While comments wait on a conversation,
// deliver looks at it now and then: one that stands idle without having
// ended its turn was cut off.
func TestCLIDeliverNoticesAStoppedShelley(t *testing.T) {
	old := sweepEvery
	sweepEvery = 0
	t.Cleanup(func() { sweepEvery = old })
	s := newSock(t)
	sh := newFakeShelley(t)
	t.Setenv("SHELLEY_CONVERSATION_ID", "c1")
	s.ok("publish", s.file("plan.html", goodPage))
	s.noNotes()
	sh.set("transcript", row("user", "x", false, true))

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, s.c, []string{"deliver", "-shelley", sh.path}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
	}()
	s.ask("plan", "@shelley make it shorter")
	has(t, sh.call()[5], "make it shorter")

	// Working: left alone, however often it is looked at.
	for range 2 {
		if got := strings.Join(sh.call(), " "); got != "client read -full c1" {
			t.Fatalf("called shelley with %q", got)
		}
	}
	if th := s.threads("plan"); th[0].Failed != "" || th[0].Answered {
		t.Fatalf("a working conversation: failed %q, answered %v", th[0].Failed, th[0].Answered)
	}

	// Idle, and the last thing in it is not the end of a turn.
	sh.set("transcript", row("agent", "", false, false)+row("user", "tool result", false, false))
	// Each comment is posted in a round of its own, after the look of the
	// round before: once the second is posted, the first look is over.
	for _, word := range []string{"ping", "pong"} {
		s.ask("plan", "@shelley "+word)
		has(t, sh.chat()[5], word)
	}
	has(t, s.threads("plan")[0].Failed, "stopped before it answered")
	stop()
	<-done
}

// Shelley's end-of-turn hook runs `spacecat turn-ended` with the event on
// stdin: that is how the page learns a comment was dealt with, or why not.
func TestCLITurnEnded(t *testing.T) {
	s := newSock(t)
	sh := newFakeShelley(t)
	t.Setenv("SHELLEY_CONVERSATION_ID", "c1")
	s.ok("publish", s.file("plan.html", goodPage))
	take := func(body string) {
		t.Helper()
		s.ask("plan", body)
		var got []struct{ ID int64 }
		s.call(s.me, "GET", "/api/inbox", nil, &got)
		s.call(s.me, "POST", "/api/inbox/ack", map[string]int64{"id": got[0].ID}, nil)
	}
	ended := func(event string) {
		t.Helper()
		if out, err := s.runIn(event, "turn-ended", "-shelley", sh.path); err != nil {
			t.Fatalf("turn-ended: %v\n%s", err, out)
		}
	}

	// A turn that ended with words: answered, and Shelley is not asked anything.
	take("@shelley make it shorter")
	ended(`{"type":"end_of_turn","conversation_id":"c1","final_response":"Done."}`)
	if th := s.threads("plan"); !th[0].Answered || th[0].Failed != "" {
		t.Fatalf("answered %v, failed %q", th[0].Answered, th[0].Failed)
	}

	// A turn that ended with none: the conversation's last message says why.
	take("@shelley add a date")
	sh.set("transcript", row("user", "x", false, false)+row("error", "LLM request failed: credits exhausted", false, false)+row("slug", "", false, false))
	ended(`{"type":"end_of_turn","conversation_id":"c1"}`)
	if got := strings.Join(sh.call(), " "); got != "client read -full c1" {
		t.Fatalf("called shelley with %q", got)
	}
	// And one that ended with no words and no error counts as ended.
	take("@shelley add a map")
	sh.set("transcript", row("user", "x", false, false)+row("agent", "", true, false))
	ended(`{"type":"end_of_turn","conversation_id":"c1"}`)
	th := s.threads("plan")
	has(t, th[1].Failed, "credits exhausted")
	if th[1].Answered || !th[2].Answered {
		t.Fatalf("answered: %v after a failure, %v after a wordless end", th[1].Answered, th[2].Answered)
	}

	has(t, s.fails("turn-ended", "-shelley", sh.path), "end-of-turn")
}

// `spacecat setup` is everything a user of a stock Shelley does once.
func TestCLISetup(t *testing.T) {
	s := newSock(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	// systemctl and loginctl are stand-ins: what setup runs is logged, and
	// loginctl answers whether the user lingers from the file linger.
	bin := t.TempDir()
	for name, script := range map[string]string{
		"systemctl": "#!/bin/sh\necho systemctl \"$@\" >> " + bin + "/ran\n[ -e " + bin + "/broken ] && { echo 'Failed to connect to bus' >&2; exit 1; }\nexit 0\n",
		"loginctl":  "#!/bin/sh\necho loginctl \"$@\" >> " + bin + "/ran\ncat " + bin + "/linger\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	ran := func() string {
		b, _ := os.ReadFile(filepath.Join(bin, "ran"))
		os.Remove(filepath.Join(bin, "ran"))
		return string(b)
	}
	linger := func(v string) { os.WriteFile(filepath.Join(bin, "linger"), []byte(v+"\n"), 0o644) }

	// One command does it all: the files, and the service started (or
	// restarted, so an upgraded spacecat is the one running).
	linger("no")
	out := s.ok("setup")
	me := s.me
	if got, want := ran(), "systemctl --user daemon-reload\nsystemctl --user enable spacecat-deliver\nsystemctl --user restart spacecat-deliver\nloginctl show-user "+me+" -p Linger --value\n"; got != want {
		t.Fatalf("setup ran:\n%s\nwant:\n%s", got, want)
	}
	// Without lingering the service stops at logout, and setup says so.
	has(t, out, "started spacecat-deliver", "sudo loginctl enable-linger "+me, "logout")
	linger("yes")
	if out := s.ok("setup"); strings.Contains(out, "enable-linger") {
		t.Fatalf("warned of lingering when the user lingers:\n%s", out)
	}
	ran()
	// A user without a systemd of their own is told what failed and what to run.
	os.WriteFile(filepath.Join(bin, "broken"), nil, 0o644)
	has(t, s.fails("setup"), "Failed to connect to bus", "systemctl --user enable --now spacecat-deliver")
	os.Remove(filepath.Join(bin, "broken"))
	read := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(home, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	hook := ".config/shelley/hooks/end-of-turn"
	has(t, read(hook), "#!/bin/sh", " turn-ended")
	if st, _ := os.Stat(filepath.Join(home, hook)); st.Mode()&0o111 == 0 {
		t.Fatal("the hook is not executable")
	}
	has(t, read(".config/agents/skills/sharing/SKILL.md"), "name: sharing", "spacecat publish", "<share_comment>", "AGENTS.md", "git push")
	has(t, read(".config/agents/skills/presenting/SKILL.md"), "name: presenting", "/present", "spacecat working")
	has(t, read(".config/systemd/user/spacecat-deliver.service"), " deliver", "Restart=always", "WantedBy=default.target")

	// Again changes nothing; a hook of the user's that runs ours is theirs
	// to keep; someone else's hook is never overwritten.
	s.ok("setup")
	theirs := "#!/bin/sh\necho mine\n" + strings.TrimPrefix(read(hook), "#!/bin/sh\n")
	if err := os.WriteFile(filepath.Join(home, hook), []byte(theirs), 0o755); err != nil {
		t.Fatal(err)
	}
	s.ok("setup")
	if read(hook) != theirs {
		t.Fatal("setup rewrote a hook that already runs turn-ended")
	}
	if err := os.WriteFile(filepath.Join(home, hook), []byte("#!/bin/sh\necho mine\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	has(t, s.fails("setup"), "end-of-turn", " turn-ended")
	if read(hook) != "#!/bin/sh\necho mine\n" {
		t.Fatal("setup overwrote a hook it did not write")
	}
}
