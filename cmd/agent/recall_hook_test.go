package main

import (
	"os"
	"path/filepath"
	"testing"
)

func hit(name, brief string, score float64) queryHit {
	return queryHit{Name: name, Brief: brief, Score: score}
}

func names(hs []queryHit) []string {
	var out []string
	for _, h := range hs {
		out = append(out, h.Name)
	}
	return out
}

func sameNames(t *testing.T, got []queryHit, want ...string) {
	t.Helper()
	g := names(got)
	if len(g) != len(want) {
		t.Fatalf("got %v, want %v", g, want)
	}
	for i := range g {
		if g[i] != want[i] {
			t.Fatalf("got %v, want %v", g, want)
		}
	}
}

func TestSelectHitsFloorAndCap(t *testing.T) {
	res := []queryHit{
		hit("a", "alpha brief", 0.6), hit("b", "beta brief", 0.5), hit("c", "gamma brief", 0.45),
		hit("d", "delta brief", 0.4), hit("e", "epsilon brief", 0.2),
	}
	sameNames(t, selectHits(res, nil, 0.35), "a", "b", "c")
}

func TestSelectHitsSkipsSeenUnlessStrong(t *testing.T) {
	res := []queryHit{
		hit("strong", "a strong match", 0.6), hit("weak", "a weak repeat", 0.45),
		hit("fresh", "something new", 0.4),
	}
	seen := map[string]bool{"strong": true, "weak": true}
	sameNames(t, selectHits(res, seen, 0.35), "strong", "fresh")
}

func TestSelectHitsDropsNearDuplicateBriefs(t *testing.T) {
	res := []queryHit{
		hit("one", "Prompt caching pays 10% of input cost on cache hits", 0.6),
		hit("two", "prompt caching pays 10% of input cost on cache hits.", 0.55),
		hit("three", "Something else entirely", 0.5),
	}
	sameNames(t, selectHits(res, nil, 0.35), "one", "three")
}

func TestRecallSeenRoundTripAndCompactClears(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if got := loadRecallSeen("s1"); len(got) != 0 {
		t.Fatalf("fresh session should have seen nothing, got %v", got)
	}
	addRecallSeen("s1", []queryHit{hit("a", "", 0.5), hit("b", "", 0.5)})
	if got := loadRecallSeen("s1"); len(got) != 2 {
		t.Fatalf("want a and b seen, got %v", got)
	} else if !got["a"] {
		t.Fatalf("want a seen, got %v", got)
	}
	if got := loadRecallSeen("s2"); len(got) != 0 {
		t.Fatalf("another session is independent, got %v", got)
	}
	clearRecallSeen("s1")
	if got := loadRecallSeen("s1"); len(got) != 0 {
		t.Fatalf("compact clears the session's seen set, got %v", got)
	}
	if got := loadRecallSeen(""); len(got) != 0 {
		t.Fatalf("no session id: nothing seen, got %v", got)
	}
}

// TestRecallHookSilentWithoutStore: in a directory with no winze store the hook
// must return before starting winze-query, not start it only to fail.
func TestRecallHookSilentWithoutStore(t *testing.T) {
	clearStoreEnv(t)
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Chdir(tmp)
	bin := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(tmp, "ran")
	script := "#!/bin/sh\ntouch " + ran + "\n"
	if err := os.WriteFile(filepath.Join(bin, "winze-query"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WINZE_BIN", bin)

	stdin := filepath.Join(tmp, "payload.json")
	if err := os.WriteFile(stdin, []byte(`{"hook_event_name":"UserPromptSubmit","prompt":"how does caching work","session_id":"s1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(stdin)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = old }()

	runRecallHook()
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("winze-query ran in a directory with no store")
	}
}
