// Command longmemeval runs winze's machinery against LongMemEval-S: it extracts
// typed personal-memory facts from each question's haystack, stores them as a
// standalone typed Go corpus, indexes and retrieves through defn, answers from
// the retrieval, and judges against gold. It reports accuracy alongside a
// per-hop timing breakdown that separates the winze-via-defn machinery
// (build + sync + retrieve) from the LLM hops (extract + answer + judge).
//
// The memory schema here is deliberately NOT winze's epistemology schema — it's
// a single Fact struct. That's the point: the substrate (build gate as
// consistency check, defn as index) is schema-agnostic, so a new domain is a
// new struct, not a rewrite.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

type runner struct {
	client        anthropic.Client
	cacheDir      string
	embedCacheDir string
	workDir       string
	stats         *usageStats
	rerank        bool // use rerankFacts (LLM relevance) instead of rankFacts (term overlap)
	semantic      bool // use semanticFuseFacts (term overlap RRF-fused with embedding cosine) instead of rankFacts
	readForce     bool // with readSession: force at least one read before the first answer
	readSession   bool // answer with a read_session tool over the raw sessions behind the facts (answerWithReads)
	temporalBoost bool // within semanticFuseFacts, RRF-fuse a third date-proximity channel for single-anchor relative-date questions; no-op unless semantic is also set
}

func nowNS() int64 { return time.Now().UnixNano() }

func main() {
	var (
		dataset       = flag.String("dataset", "", "path to longmemeval_s.json (required)")
		cacheDir      = flag.String("cache", "", "extraction cache dir (default: <work>/cache)")
		workDir       = flag.String("work", "", "working dir for generated stores (required)")
		nTemporal     = flag.Int("temporal", 2, "number of temporal-reasoning questions")
		nKnowledge    = flag.Int("knowledge", 2, "number of knowledge-update questions")
		nSingle       = flag.Int("single", 1, "number of single-session-user questions")
		nMulti        = flag.Int("multi", 0, "number of multi-session questions")
		nAsst         = flag.Int("assistant", 0, "number of single-session-assistant questions")
		nPref         = flag.Int("preference", 0, "number of single-session-preference questions")
		topK          = flag.Int("k", 120, "retrieval top-k facts fed to the answerer. History: 15 (no recorded rationale) -> 60 -> 120. The 2026-08-07 sweep over all 500 oracle questions, extraction held fixed, scored 421/431/424/427 at k=60/120/250/500, so 120 is the peak and the curve turns over rather than saturating. Do not read that as headroom found: recovery of the 15 multi-session failures that overflowed k=60 goes 1/7/4/5, and non-monotone recovery is impossible if capacity is the binding constraint, so past ~120 the extra slots are displacing useful facts rather than admitting them. Beware the noise floor when re-measuring -- 10 of 500 questions flip between two runs at identical k and identical extraction, so only the total moves meaningfully, not a per-type story. Costs answerer input tokens only; retrieval searches the whole store either way. See docs/benchmark.md.")
		kMulti        = flag.Int("k-multi", 0, "override -k for multi-session questions only; 0 = use -k for every type (default). Multi-session sessions have more distinct facts by construction (multiple sessions per question), so the same k=120 window that suits every other type may be the wrong ceiling specifically here -- but the 2026-08-07 sweep already found a BLANKET k increase non-monotone and net-negative elsewhere (knowledge-update, preference), so this is scoped rather than raising -k for everyone. Extraction is k-independent (cached per session), so sweeping this costs answer+judge only, not re-extraction.")
		dryRun        = flag.Bool("dry-run", false, "select subset and report shape only; no API calls")
		probe         = flag.Bool("probe", false, "report whether gold answer turns survive renderSession truncation; no API calls")
		batch         = flag.Bool("batch", false, "extract through the Message Batches API at 50% off before running. Asynchronous -- the batch may take minutes to hours -- so this is for large unattended runs, not the interactive loop. Extraction is 97% of a run's spend and every call is independent, so the discount is a straight halving with no effect on the model, the prompts or the sampling. Fills the same content-keyed cache the live path uses, then the run proceeds warm.")
		raw           = flag.Bool("raw", false, "CONTROL: skip the lens, the typed store, defn and ranking entirely -- hand the answerer the chat history verbatim. Same answerer, same judge, same temperature. If this matches the pipeline's score, the pipeline is not earning its keep on this dataset, which is the one comparison every number here has been missing.")
		rerank        = flag.Bool("rerank", true, "retrieve by LLM relevance judgment (one Haiku call per question, cmd/query's already-shipped winze_recall reranker mechanism ported to facts) on top of whatever -semantic is set to. Default as of 2026-09-10: with -semantic (also default), the LLM's candidate pool is drawn from the semantic-fused order (rerankFusedFacts) instead of plain term overlap -- fixes the rerankCap blind spot at the source (term overlap can score a genuinely relevant fact at 0 on a plural/synonym mismatch, excluding it from the LLM's pool before the LLM ever sees it) rather than just widening the cap, which previously regressed net -6 by asking Haiku to rank too long a list. Measured against every question currently wrong under -semantic alone: 14/59 (24%) flip to correct, spanning five of six question types. A same-day regression check against the 30-question sample used throughout this file (25/30 both before and after, zero regressions, zero incidental changes) found no downside signal, though that check is n=30, not a full-500 confirmation. Pass -rerank=false to recover plain -semantic. With -semantic=false too, this is the original rerankFacts: LLM judgment over a plain-term-overlap-prefiltered pool. Reuses the already-extracted, already-cached fact set -- costs one small rerank call on top of an otherwise-warm run, zero re-extraction. Fails open to the next-strongest channel available on any rerank error.")
		semanticFlag  = flag.Bool("semantic", true, "retrieve via RRF fusion of term-overlap and embedding-cosine ranking (local ollama, all-minilm by default -- override with WINZE_EMBED_MODEL) instead of rankFacts's term overlap alone. Default as of 2026-09-10: measured 441/500 (88.2%) vs term-overlap's 409/500 (81.8%) on the identical full 500-haystack-question set, diffed flip by flip (44 wins, 12 regressions, every regression individually read) -- the strongest-evidenced retrieval mode this project has, and there was no reason left for it to still require an explicit flag. Pass -semantic=false to recover the old term-overlap-only baseline for an A/B comparison. Targets the class of miss term overlap structurally can't reach: real signal present with zero vocabulary overlap between the question and the fact (see ROADMAP.md's 35a27287 finding). Embeddings are disk-cached by content hash exactly like extraction, so a warm rerun costs nothing and a cold run pays one local ollama call per fact, not an API call. Fails open to rankFacts if ollama is unreachable.")
		readForce     = flag.Bool("read-force", false, "with -read-session, force at least one session read before the answerer may answer (tool_choice any on the first turn).")
		readSession   = flag.Bool("read-session", false, "give the answerer a read_session tool: facts are tagged with a neutral session alias and the answerer may read up to maxSessionReads raw sessions before answering (answerWithReads, readsession.go). Targets the misses where extraction dropped or misread the deciding detail. On the 47 oracle questions where the facts-only answerer and the -raw control disagreed, optional reads recovered 7 of its 21 misses vs 6 for a no-tool rerun; -read-force recovered 12 with none lost. Costs answer calls only; extraction is unchanged.")
		temporalBoost = flag.Bool("temporal-boost", false, "within -semantic, RRF-fuse a third date-proximity channel for questions that resolve to a single relative-date anchor (\"two weeks ago\", \"last Saturday\", a named holiday) -- see resolveAnchorDate, temporal.go. Deliberately excludes order/sequence and event-to-event questions, which need multi-event coverage rather than one guessed anchor. Not yet promoted to default: a targeted --only run against the 18 currently-wrong temporal-reasoning questions found only one fix (gpt4_e414231f) that held across a repeat run -- two more flipped in one run but not the other, indistinguishable from this project's own documented run-to-run answer/judge noise at this sample size. No-op without -semantic, since it only wires into semanticFuseFacts. Pure local scoring, no LLM call, no re-extraction.")
		conc          = flag.Int("concurrency", 8, "questions run at once. The loop is ~99% blocked on the API -- 12.5s extract + 2.5s answer + 1.1s judge against 0.9s of winze machinery per question -- so this is close to a linear speedup until the API rate limit or the per-question `go build` becomes the constraint. 1 restores the old serial behaviour, which is what a concurrency bug should be diffed against.")
		only          = flag.String("only", "", "comma-separated question ids (prefixes ok) to run instead of the per-type quota. For testing a hypothesis about specific failures without paying for the whole subset -- a lensVersion bump makes every question cold, so a six-question check costs six extractions rather than sixty.")
		baseline      = flag.String("baseline", "", "write per-question outcomes (qid, gold, answer, verdict) as JSONL to this path, for diffing the next configuration against this one question by question. Omits timings on purpose -- they churn every row on every run.")
	)
	flag.Parse()

	if *dataset == "" || *workDir == "" {
		fmt.Fprintln(os.Stderr, "usage: longmemeval --dataset <path> --work <dir> [flags]")
		os.Exit(2)
	}
	if *temporalBoost && !*semanticFlag {
		fmt.Fprintln(os.Stderr, "-temporal-boost has no effect without -semantic (it only wires into semanticFuseFacts)")
		os.Exit(2)
	}
	// The extraction cache defaults to a stable per-user location, NOT a
	// subdirectory of --work. It used to live under the workdir, which meant a
	// new workdir silently re-extracted everything: one evening of experiments
	// left eleven cache directories holding 1,903 entries for at most ~950
	// distinct sessions, with the same 102 sessions paid for three times over.
	//
	// Sharing one directory across every run is safe by construction, because
	// the key is sha256(lensVersion + model + session body). Two runs with
	// different prompts cannot collide, and two runs with the same prompt
	// SHOULD hit -- including across datasets, since the oracle set's evidence
	// sessions also appear inside the longmemeval_s haystack and are
	// byte-identical there.
	cache := *cacheDir
	if cache == "" {
		if base, err := os.UserCacheDir(); err == nil {
			cache = filepath.Join(base, "winze-longmemeval", "extractions")
		} else {
			cache = filepath.Join(*workDir, "cache")
		}
	}
	if err := os.MkdirAll(cache, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir cache: %v\n", err)
		os.Exit(1)
	}
	// Embeddings share extraction's parent directory (winze-longmemeval) as a
	// sibling, not a subdirectory of --work, for the same cross-run reuse
	// reason: embeddings are also content-hash keyed and safe to share.
	embedCache := filepath.Join(filepath.Dir(cache), "embeddings")
	if err := os.MkdirAll(embedCache, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir embed cache: %v\n", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(*workDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir work: %v\n", err)
		os.Exit(1)
	}

	quota := map[string]int{
		"temporal-reasoning":        *nTemporal,
		"knowledge-update":          *nKnowledge,
		"single-session-user":       *nSingle,
		"multi-session":             *nMulti,
		"single-session-assistant":  *nAsst,
		"single-session-preference": *nPref,
	}
	var questions []Question
	var err error
	if *only != "" {
		var ids []string
		for _, id := range strings.Split(*only, ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
		questions, err = selectByID(*dataset, ids)
	} else {
		questions, err = selectSubset(*dataset, quota)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "select subset: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("selected %d questions: %s\n", len(questions), quotaSummary(questions))

	if *dryRun {
		for _, q := range questions {
			fmt.Printf("  %s [%s] %d sessions — %q\n", q.QuestionID, q.QuestionType, len(q.HaystackSessions), q.Question)
		}
		return
	}

	if *probe {
		probeTruncation(questions)
		return
	}

	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	if apiKey == "" {
		apiKey = loadEnvKey("ANTHROPIC_API_KEY")
	}
	if apiKey == "" {
		fmt.Fprintln(os.Stderr, "ANTHROPIC_API_KEY required (env or ./.env)")
		os.Exit(1)
	}

	r := &runner{
		client:        anthropic.NewClient(option.WithAPIKey(apiKey)),
		cacheDir:      cache,
		embedCacheDir: embedCache,
		workDir:       *workDir,
		stats:         &usageStats{perModel: map[string]*modelUsage{}},
		rerank:        *rerank,
		semantic:      *semanticFlag,
		temporalBoost: *temporalBoost,
		readSession:   *readSession,
		readForce:     *readForce,
	}

	if *batch && !*raw {
		if err := warmCacheByBatch(context.Background(), r.client, cache, questions); err != nil {
			fmt.Fprintf(os.Stderr, "batch extraction: %v\n", err)
			os.Exit(1)
		}
	}

	work := func(q Question) (resultRow, error) {
		k := *topK
		if *kMulti > 0 && q.QuestionType == "multi-session" {
			k = *kMulti
		}
		return r.runQuestion(q, k)
	}
	if *raw {
		fmt.Println("RAW CONTROL: no extraction, no store, no defn, no retrieval -- chat history straight to the answerer")
		work = r.runQuestionRaw
	}
	rows, errored := runAll(os.Stdout, os.Stderr, questions, *conc, work)

	report(rows, errored, r.stats)

	if *baseline != "" {
		if err := writeBaseline(*baseline, questions, rows); err != nil {
			fmt.Fprintf(os.Stderr, "write baseline: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("\nbaseline written: %s (%d rows)\n", *baseline, len(rows))
	}
}

// runQuestion runs the full loop for one question, timing each hop.
func (r *runner) runQuestion(q Question, k int) (resultRow, error) {
	row := resultRow{qid: q.QuestionID, qtype: q.QuestionType, sessions: len(q.HaystackSessions)}

	// Map session id -> date for attaching temporal context to facts.
	dateOf := map[string]string{}
	for i, sid := range q.HaystackSessionIDs {
		if i < len(q.HaystackDates) {
			dateOf[sid] = q.HaystackDates[i]
		}
	}

	// Extract (per session, cached).
	tExtract := nowNS()
	var facts []Fact
	for i, sess := range q.HaystackSessions {
		sid := ""
		if i < len(q.HaystackSessionIDs) {
			sid = q.HaystackSessionIDs[i]
		}
		ex, err := r.extractSession(sid, sess)
		if err != nil {
			return row, err
		}
		if ex.Truncated {
			row.truncated++
		}
		if ex.Retried {
			row.retried++
		}
		for _, f := range ex.Facts {
			facts = append(facts, Fact{
				Attribute: f.Attribute, Value: f.Value, Kind: f.Kind,
				Date: dateOf[sid], Session: sid, Quote: f.Quote,
			})
		}
	}
	row.extractNS = nowNS() - tExtract
	row.facts = len(facts)

	// Build the typed store (build gate as consistency check).
	tBuild := nowNS()
	dir, err := r.buildStore(q.QuestionID, facts)
	if err != nil {
		return row, err
	}
	row.buildNS = nowNS() - tBuild

	// Sync through defn + retrieve.
	retrieved, syncNS, retrieveNS, err := r.syncAndRetrieve(dir, q.Question, q.QuestionType, q.QuestionDate, k)
	if err != nil {
		return row, err
	}
	row.syncNS, row.retrieveNS, row.retrieved = syncNS, retrieveNS, len(retrieved)

	// Answer.
	tAns := nowNS()
	var ans string
	if r.readSession {
		var reads []string
		ans, reads, err = r.answerWithReads(q, retrieved)
		if err == nil {
			fmt.Fprintf(os.Stderr, "reads %s %d %v\n", q.QuestionID, len(reads), reads)
		}
	} else {
		ans, err = r.answer(q.Question, q.QuestionDate, retrieved)
	}
	if err != nil {
		return row, err
	}
	row.answerNS = nowNS() - tAns
	row.answer = ans

	// Judge.
	tJudge := nowNS()
	correct, err := r.judge(q.Question, string(q.Answer), ans)
	if err != nil {
		return row, err
	}
	row.judgeNS = nowNS() - tJudge
	row.correct = correct
	return row, nil
}

func quotaSummary(qs []Question) string {
	counts := map[string]int{}
	for _, q := range qs {
		counts[q.QuestionType]++
	}
	var parts []string
	for t, n := range counts {
		parts = append(parts, fmt.Sprintf("%d %s", n, t))
	}
	return strings.Join(parts, ", ")
}

// loadEnvKey reads a single key from ./.env (KEY=VALUE), for local runs.
func loadEnvKey(key string) string {
	f, err := os.Open(".env")
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// selectByID streams the dataset and returns exactly the named questions, in
// dataset order, ignoring the per-type quota entirely.
//
// This exists so a hypothesis about six failing questions can be tested by
// running six questions. The quota path cannot express that: it selects the
// first N of each type in file order, so reaching one specific failure means
// paying for every question ahead of it. A lensVersion bump then makes the
// whole thing cold. Two of today's measurements spent a full sixty-question
// re-extraction to learn something four questions would have shown.
//
// IDs may be given as prefixes, matching how the report and baselines print
// them.
func selectByID(path string, ids []string) ([]Question, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("read opening token: %w", err)
	}

	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	var out []Question
	seen := map[string]bool{}
	for dec.More() && len(out) < len(ids) {
		var q Question
		if err := dec.Decode(&q); err != nil {
			return nil, fmt.Errorf("decode record: %w", err)
		}
		for id := range want {
			if seen[id] || !strings.HasPrefix(q.QuestionID, id) {
				continue
			}
			seen[id] = true
			out = append(out, q)
			break
		}
	}
	// A typo in an id is silent otherwise — the run just comes up short and
	// looks like a smaller subset was intended.
	var missing []string
	for _, id := range ids {
		if !seen[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("--only: no question matched %s", strings.Join(missing, ", "))
	}
	return out, nil
}
