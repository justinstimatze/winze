package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// recallRepeatScore is the higher floor a memory already injected this session
// must clear to be injected again. Below it, the session already holds the text.
const recallRepeatScore = 0.55

// briefDupJaccard is the word-set overlap at which two briefs count as the same
// memory said twice, and only the higher-ranked one is injected.
const briefDupJaccard = 0.8

// recallSeenMaxAge is how long a session's seen file is kept; older ones are
// pruned on the next write.
const recallSeenMaxAge = 7 * 24 * time.Hour

// selectHits picks up to recallTopN hits from res (sorted by score, best first)
// that clear floor, skipping a memory the session has already seen unless it
// clears recallRepeatScore, and skipping a brief that near-duplicates one
// already picked.
func selectHits(res []queryHit, seen map[string]bool, floor float64) []queryHit {
	var picked []queryHit
	var pickedWords []map[string]bool
	for _, h := range res {
		if len(picked) >= recallTopN {
			break
		}
		if !clearsFloor(h, seen, floor) {
			continue
		}
		words := briefWords(h.Brief)
		if nearDuplicate(words, pickedWords) {
			continue
		}
		picked = append(picked, h)
		pickedWords = append(pickedWords, words)
	}
	return picked
}

// clearsFloor: a new memory needs floor, a repeat needs recallRepeatScore.
func clearsFloor(h queryHit, seen map[string]bool, floor float64) bool {
	if seen[h.Name] {
		return h.Score >= recallRepeatScore && h.Score >= floor
	}
	return h.Score >= floor
}

func nearDuplicate(words map[string]bool, picked []map[string]bool) bool {
	for _, w := range picked {
		if jaccard(words, w) >= briefDupJaccard {
			return true
		}
	}
	return false
}

var nonWord = regexp.MustCompile(`[^\p{L}\p{N}%]+`)

func briefWords(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range nonWord.Split(strings.ToLower(s), -1) {
		if w != "" {
			out[w] = true
		}
	}
	return out
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for w := range a {
		if b[w] {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

// recallSeenPath is the per-session file of memory names already injected.
func recallSeenPath(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "winze", "recall-"+filepath.Base(filepath.Clean("/"+sessionID)))
}

func loadRecallSeen(sessionID string) map[string]bool {
	seen := map[string]bool{}
	path := recallSeenPath(sessionID)
	if path == "" {
		return seen
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return seen
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" {
			seen[line] = true
		}
	}
	return seen
}

// addRecallSeen appends the injected names and prunes other sessions' files
// past recallSeenMaxAge.
func addRecallSeen(sessionID string, hits []queryHit) {
	path := recallSeenPath(sessionID)
	if path == "" || len(hits) == 0 {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	var b strings.Builder
	for _, h := range hits {
		b.WriteString(h.Name + "\n")
	}
	_, _ = f.WriteString(b.String())
	_ = f.Close()
	pruneRecallSeen(dir)
}

// pruneRecallSeen removes seen files untouched for recallSeenMaxAge.
func pruneRecallSeen(dir string) {
	old, _ := filepath.Glob(filepath.Join(dir, "recall-*"))
	for _, p := range old {
		if fi, err := os.Stat(p); err == nil && time.Since(fi.ModTime()) > recallSeenMaxAge {
			_ = os.Remove(p)
		}
	}
}

// clearRecallSeen forgets what the session was shown; a compaction may have
// dropped those injections from context.
func clearRecallSeen(sessionID string) {
	if path := recallSeenPath(sessionID); path != "" {
		_ = os.Remove(path)
	}
}
