package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
)

// maxSessionReads caps the tool loop. A question cites at most a handful of
// sessions on the oracle set, and an unbounded loop on the haystack set would
// let the answerer re-read the whole history, which is the raw control by
// another name.
const maxSessionReads = 4

// readSessionAddendum is appended to answerSystem when -read-session is set.
// It is a second system block, so answerSystem itself stays byte-identical
// to the facts-only path and the comparison varies one thing. %d is
// maxSessionReads.
const readSessionAddendum = `You also have a read_session tool. Every fact is tagged with the session it was extracted from, e.g. (s2). The facts are a lossy summary written by another model: it can drop details (a duration, a name, a number) and it can misread status (calling something "old" or "previous" that the user still has).

Read a session before answering when:
- a detail the question asks for is missing from the facts, before you say you don't know;
- the question counts or totals things, and the facts for one item are thin or ambiguous about whether it still counts;
- a fact's interpretation, not just its value, decides the answer.

Do not read a session to second-guess facts that already answer the question directly and consistently. The raw session is the source of truth when it and a fact disagree. You may read at most %d sessions.`

// sessionAliases maps each of a question's sessions to a neutral alias (s1,
// s2, ...), returned in session order. The real ids cannot be shown: on
// LongMemEval the evidence sessions are named answer_<hash>, which would point
// the answerer at the gold.
func sessionAliases(q Question) (alias map[string]string, byAlias map[string]int, ordered []string) {
	alias = map[string]string{}
	byAlias = map[string]int{}
	for i, sid := range q.HaystackSessionIDs {
		a := fmt.Sprintf("s%d", i+1)
		alias[sid] = a
		byAlias[a] = i
		ordered = append(ordered, a)
	}
	return alias, byAlias, ordered
}

// answerWithReads is answer plus a read_session tool: the facts stay the
// first thing the answerer sees, and the raw session behind any fact is one
// tool call away. Returns the answer and the aliases it read, in order.
func (r *runner) answerWithReads(q Question, facts []Fact) (string, []string, error) {
	alias, byAlias, avail := sessionAliases(q)

	var b strings.Builder
	fmt.Fprintf(&b, "Question (asked on %s): %s\n\n", q.QuestionDate, q.Question)
	b.WriteString("Retrieved memory facts:\n")
	if len(facts) == 0 {
		b.WriteString("(none)\n")
	}
	for _, f := range facts {
		fmt.Fprintf(&b, "- [%s] (%s) %s = %s (%s) — %q\n", f.Date, alias[f.Session], f.Attribute, f.Value, f.Kind, f.Quote)
	}
	fmt.Fprintf(&b, "\nSessions available to read_session: %s\n", strings.Join(avail, ", "))

	tool := anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
		Name:        "read_session",
		Description: anthropic.String("Return the verbatim turns of one past session, with its date."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"session": map[string]any{
					"type":        "string",
					"description": "The session alias a fact is tagged with, e.g. s2.",
				},
			},
			Required: []string{"session"},
		},
	}}
	// Tools precede system in the cached prefix, so the marker on the last
	// system block caches tool schema, answerSystem and the addendum together.
	system := []anthropic.TextBlockParam{
		{Text: answerSystem},
		{Text: fmt.Sprintf(readSessionAddendum, maxSessionReads), CacheControl: anthropic.CacheControlEphemeralParam{TTL: anthropic.CacheControlEphemeralTTLTTL1h}},
	}
	msgs := []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(b.String()))}

	var reads []string
	for {
		params := anthropic.MessageNewParams{
			Model:       anthropic.ModelClaudeSonnet4_6,
			MaxTokens:   1024,
			Temperature: anthropic.Float(0),
			System:      system,
			Tools:       []anthropic.ToolUnionParam{tool},
			Messages:    msgs,
		}
		switch {
		case len(reads) >= maxSessionReads:
			params.ToolChoice = anthropic.ToolChoiceUnionParam{OfNone: &anthropic.ToolChoiceNoneParam{}}
		case r.readForce && len(reads) == 0:
			// The facts-first answerSystem pulls the answerer toward answering
			// from facts alone, so left to choose it skipped the read on 12 of
			// the 21 misses it exists for. Forcing the first read moves that
			// judgment from prose into the request.
			params.ToolChoice = anthropic.ToolChoiceUnionParam{OfAny: &anthropic.ToolChoiceAnyParam{}}
		}
		resp, err := r.client.Messages.New(context.Background(), params)
		if err != nil {
			return "", reads, fmt.Errorf("answer API error: %w", err)
		}
		r.stats.record(string(anthropic.ModelClaudeSonnet4_6), resp.Usage.InputTokens, resp.Usage.CacheReadInputTokens, resp.Usage.OutputTokens)

		var results []anthropic.ContentBlockParamUnion
		var text string
		for _, block := range resp.Content {
			switch block.Type {
			case "text":
				text = strings.TrimSpace(block.Text)
			case "tool_use":
				tu := block.AsToolUse()
				var in struct {
					Session string `json:"session"`
				}
				_ = json.Unmarshal(tu.Input, &in)
				a := strings.TrimSpace(in.Session)
				i, ok := byAlias[a]
				if !ok {
					results = append(results, anthropic.NewToolResultBlock(tu.ID, fmt.Sprintf("no session %q; available: %s", a, strings.Join(avail, ", ")), true))
					continue
				}
				reads = append(reads, a)
				date := ""
				if i < len(q.HaystackDates) {
					date = q.HaystackDates[i]
				}
				results = append(results, anthropic.NewToolResultBlock(tu.ID, fmt.Sprintf("session %s (%s)\n%s", a, date, renderSession(q.HaystackSessions[i])), false))
			}
		}
		if len(results) == 0 {
			if text == "" {
				return "", reads, fmt.Errorf("no text in answer response")
			}
			return text, reads, nil
		}
		msgs = append(msgs, resp.ToParam(), anthropic.NewUserMessage(results...))
	}
}
