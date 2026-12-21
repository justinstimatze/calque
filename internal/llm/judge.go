// Package llm is calque's behavioral-equivalence oracle — the precision half of
// the Type-4 loop. The signature-recall pass (internal/code) is high-recall but
// low-precision: it proposes function pairs that SHARE a type signature, many of
// which do different jobs. This package adjudicates each candidate with an LLM:
// "are these two functions the same contract?" — the judgment a human equivalence
// oracle would make, automated.
//
// Deliberately stdlib-only (calque is a zero-dependency single binary; it shells
// out rather than embed). One POST to /v1/messages, parsed defensively. Results
// are content-hash cached to disk so re-runs over unchanged code are free (the
// API-cost discipline: never pay twice for the same pair).
package llm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Verdict is the oracle's judgment on one candidate pair, classified into calque's
// registry taxonomy so the output is directly actionable.
type Verdict struct {
	Class      string `json:"class"`      // drift | contracted-twin-ok | false-alarm
	Confidence string `json:"confidence"` // low | medium | high
	Reason     string `json:"reason"`
	Cached     bool   `json:"-"` // true if served from disk, not the API
}

// Verdict classes — calque's registry taxonomy, named once here (the judge owns
// the vocabulary) so the ~half-dozen comparison sites across the CLI reference one
// definition instead of bare literals. The judge SYSTEM PROMPT and the on-disk
// registry strings are the wire format these mirror, so the values are fixed.
const (
	ClassDrift            = "drift"
	ClassContractedTwinOK = "contracted-twin-ok"
	ClassFalseAlarm       = "false-alarm"
)

// IsTwin reports whether the pair shares a contract at all (drift OR an intentional
// twin) — i.e. anything but a false-alarm.
func (v Verdict) IsTwin() bool { return v.Class == ClassDrift || v.Class == ClassContractedTwinOK }

// IsDrift reports the actionable case: two independent impls that can diverge.
func (v Verdict) IsDrift() bool { return v.Class == ClassDrift }

// PairInput is the two functions to judge.
type PairInput struct {
	AKey, ASource string
	BKey, BSource string
	Sig           string // the shared signature that made them candidates
}

// doer is the HTTP surface (so tests inject a fake without a network or key).
type doer interface {
	Do(*http.Request) (*http.Response, error)
}

// Judge holds the model + credentials + cache for a run.
type Judge struct {
	model    string
	apiKey   string
	cacheDir string
	http     doer
}

const defaultModel = "claude-opus-5-5"

// noForcedTool lists model prefixes that reject a forced tool_choice with a 400. They get
// the verdict tool with tool_choice auto, adaptive thinking at effort low, and a system
// line asking for the call; strict keeps the schema guarantee the forced call gave.
var noForcedTool = []string{"claude-sonnet-5-6", "claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5"}

func forcesTool(model string) bool {
	for _, p := range noForcedTool {
		if strings.HasPrefix(model, p) {
			return false
		}
	}
	return true
}

// NewJudge builds a judge from the environment. CALQUE_API_KEY or ANTHROPIC_API_KEY
// is required (the oracle makes paid API calls — fail loudly if absent rather than
// silently degrade). CALQUE_JUDGE_MODEL overrides the model (set it to
// claude-haiku-5-5 for cheap bulk judging). CALQUE_JUDGE_CACHE overrides the cache
// dir (default: user cache dir / calque / judge).
func NewJudge() (*Judge, error) {
	key := os.Getenv("CALQUE_API_KEY")
	if key == "" {
		key = os.Getenv("ANTHROPIC_API_KEY")
	}
	if key == "" {
		return nil, fmt.Errorf("no API key — set ANTHROPIC_API_KEY (or CALQUE_API_KEY) to use the LLM judge")
	}
	model := os.Getenv("CALQUE_JUDGE_MODEL")
	if model == "" {
		model = defaultModel
	}
	cache := os.Getenv("CALQUE_JUDGE_CACHE")
	if cache == "" {
		if d, err := os.UserCacheDir(); err == nil {
			cache = filepath.Join(d, "calque", "judge")
		} else {
			cache = filepath.Join(os.TempDir(), "calque-judge-cache")
		}
	}
	return &Judge{
		model:    model,
		apiKey:   key,
		cacheDir: cache,
		http:     &http.Client{Timeout: 120 * time.Second},
	}, nil
}

// Model reports the model in use (for the report header).
func (j *Judge) Model() string { return j.model }

// NewJudgeModel is NewJudge with an explicit model override — used by the synthetic
// harness to REWRITE with a different model than it JUDGES with, breaking the
// same-model self-recognition confound (a judge can spot its own rewriting style).
func NewJudgeModel(model string) (*Judge, error) {
	j, err := NewJudge()
	if err != nil {
		return nil, err
	}
	if model != "" {
		j.model = model
	}
	return j, nil
}

// schemaVersion is bumped whenever the prompt or verdict shape changes, so old
// cached verdicts (a different schema) are not read back.
const schemaVersion = "v3-tool"

// cacheKey hashes everything that affects the verdict: schema + model + both
// sources. A body edit, model change, or prompt/schema bump re-judges; an
// unchanged pair is a free disk read.
func (j *Judge) cacheKey(in PairInput) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00%s", schemaVersion, j.model, in.AKey, in.ASource, in.BKey, in.BSource)
	return hex.EncodeToString(h.Sum(nil))
}

// JudgePair returns the oracle's verdict, from cache when possible.
func (j *Judge) JudgePair(ctx context.Context, in PairInput) (Verdict, error) {
	key := j.cacheKey(in)
	if v, ok := j.readCache(key); ok {
		v.Cached = true
		return v, nil
	}
	v, err := j.callAPI(ctx, in)
	if err != nil {
		return Verdict{}, err
	}
	j.writeCache(key, v)
	return v, nil
}

func (j *Judge) readCache(key string) (Verdict, bool) {
	b, err := os.ReadFile(filepath.Join(j.cacheDir, key+".json"))
	if err != nil {
		return Verdict{}, false
	}
	var v Verdict
	if json.Unmarshal(b, &v) != nil {
		return Verdict{}, false
	}
	return v, true
}

func (j *Judge) writeCache(key string, v Verdict) {
	if os.MkdirAll(j.cacheDir, 0o755) != nil {
		return // cache is best-effort; a write failure must not break the run
	}
	if b, err := json.Marshal(v); err == nil {
		_ = os.WriteFile(filepath.Join(j.cacheDir, key+".json"), b, 0o644)
	}
}

const judgeSystem = `You are a code-equivalence judge for calque, a dual-path drift detector.
Two functions share a CONTRACT when, given equivalent inputs, a caller expects equivalent
observable results — the same role and responsibility — regardless of how differently they
are written. Classify the pair into exactly one class:

- "drift": two INDEPENDENT implementations of the same contract that can diverge (or already
  have). Neither calls the other; each could be edited without the other following. This is
  the dangerous case — a maintainer should collapse them to one source of truth. (Example:
  two functions that both resolve a session's worktree, one reading a JSON file and one
  rebuilding from git, whose fields have already drifted apart.)

- "contracted-twin-ok": the same contract, but the parallelism is INTENTIONAL and safe — a
  thin wrapper/adapter that delegates to the other, or a deliberately mirrored pair. Collapsing
  would remove intended indirection; the right action is to pin them with a differential test,
  not merge them.

- "false-alarm": NOT the same contract. They merely share a type signature but do different
  jobs (insert vs update, find-by-X vs find-by-Y, escalate vs cap), OR one is a higher-level
  dispatcher that delegates to the other while adding real logic of its own (a layering
  relationship, not a duplicate). A shared shape is not a shared contract.

Give the verdict by calling the verdict tool: class, confidence, and a one-sentence reason.`

// verdictTool is the structured-output shape of a verdict. Strict, so the class and
// confidence come back as one of the enum values and nothing else.
var verdictTool = map[string]any{
	"name":        "verdict",
	"description": "Record the classification of the function pair.",
	"strict":      true,
	"input_schema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"class":      map[string]any{"type": "string", "enum": []string{ClassDrift, ClassContractedTwinOK, ClassFalseAlarm}},
			"confidence": map[string]any{"type": "string", "enum": []string{"low", "medium", "high"}},
			"reason":     map[string]any{"type": "string"},
		},
		"required":             []string{"class", "confidence", "reason"},
		"additionalProperties": false,
	},
}

// apiRequest / apiResponse are the minimal /v1/messages shapes calque needs.
type apiContentText struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

// requestBody builds the /v1/messages body. A non-nil tool is offered as the only way
// to answer. The system prompt carries cache_control, so repeated judge or rewrite
// calls read it from the prompt cache.
func (j *Judge) requestBody(system, user string, maxTokens int, tool map[string]any) map[string]any {
	if strings.HasPrefix(j.model, "claude-") && !strings.Contains(j.model, "-4-") {
		// 5.x tokenizer counts the same text as about 30% more tokens, and adaptive
		// thinking draws on the same cap.
		maxTokens = maxTokens*13/10 + 4096
	}
	body := map[string]any{
		"model":      j.model,
		"max_tokens": maxTokens,
		"messages":   []map[string]any{{"role": "user", "content": user}},
	}
	if tool != nil {
		body["tools"] = []map[string]any{tool}
		body["tool_choice"] = map[string]any{"type": "tool", "name": tool["name"]}
		if !forcesTool(j.model) {
			body["tool_choice"] = map[string]any{"type": "auto"}
			body["output_config"] = map[string]any{"effort": "low"}
			system += fmt.Sprintf("\n\nAnswer only by calling the %s tool, exactly once.", tool["name"])
		}
	}
	body["system"] = []map[string]any{{"type": "text", "text": system, "cache_control": map[string]any{"type": "ephemeral"}}}
	return body
}

func (j *Judge) callAPI(ctx context.Context, in PairInput) (Verdict, error) {
	user := fmt.Sprintf("Shared signature: %s\n\nFunction A — %s:\n```\n%s\n```\n\nFunction B — %s:\n```\n%s\n```\n\nClassify the relationship.",
		in.Sig, in.AKey, in.ASource, in.BKey, in.BSource)
	blocks, err := j.complete(ctx, judgeSystem, user, 2048, verdictTool)
	if err != nil {
		return Verdict{}, err
	}
	return parseVerdict(blocks)
}

// complete is the shared /v1/messages call: system + one user turn → the response's
// text blocks. Used by both the judge and the rewriter (the synthetic-corpus harness).
func (j *Judge) complete(ctx context.Context, system, user string, maxTokens int, tool map[string]any) ([]apiContentText, error) {
	body := j.requestBody(system, user, maxTokens, tool)
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-api-key", j.apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")

	resp, err := j.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var raw struct {
		Content    []apiContentText `json:"content"`
		StopReason string           `json:"stop_reason"`
		Error      *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("llm: decoding API response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if raw.Error != nil {
			msg = raw.Error.Message
		}
		return nil, fmt.Errorf("llm: API error: %s", msg)
	}
	switch raw.StopReason {
	case "refusal":
		return nil, fmt.Errorf("llm: model declined (stop_reason refusal)")
	case "max_tokens":
		return nil, fmt.Errorf("llm: response truncated at max_tokens=%v", body["max_tokens"])
	}
	return raw.Content, nil
}

const rewriteSystem = `You are generating test data for a clone-detection benchmark. Rewrite the given
TypeScript function to be BEHAVIORALLY IDENTICAL — the same observable result for every input — but
TEXTUALLY DISSIMILAR from the original: change the function name to a different but plausible name,
rename every local variable, restructure the control flow, and substitute equivalent-but-different
idioms and helper calls where natural. KEEP the parameter types and the return type exactly as given
(the benchmark groups by type signature). Do not change observable behavior. Output ONLY the rewritten
function source — no prose, no markdown fences.`

var fenceRe = regexp.MustCompile("(?s)```[a-zA-Z]*\\n?(.*?)```")

// Rewrite produces a behaviorally-identical, textually-dissimilar variant of a
// function — the ground-truth Type-4 twin for the recall measurement. Strips any
// markdown fence the model adds.
func (j *Judge) Rewrite(ctx context.Context, source string) (string, error) {
	blocks, err := j.complete(ctx, rewriteSystem, "```\n"+source+"\n```", 4096, nil)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	for _, b := range blocks {
		if b.Type == "text" {
			sb.WriteString(b.Text)
		}
	}
	out := strings.TrimSpace(sb.String())
	if m := fenceRe.FindStringSubmatch(out); m != nil {
		out = strings.TrimSpace(m[1])
	}
	return out, nil
}

var jsonObjRe = regexp.MustCompile(`(?s)\{.*\}`)

// parseVerdict reads the verdict tool call. With no tool call, it falls back to the
// first {...} object across the text blocks, which is how a model answers when a
// gateway drops the tool.
func parseVerdict(blocks []apiContentText) (Verdict, error) {
	if in := verdictToolInput(blocks); in != nil {
		var v Verdict
		if err := json.Unmarshal(in, &v); err != nil {
			return Verdict{}, fmt.Errorf("judge: malformed verdict tool input %s: %w", in, err)
		}
		return normalizeVerdict(v), nil
	}
	var text strings.Builder
	for _, b := range blocks {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	m := jsonObjRe.FindString(text.String())
	if m == "" {
		return Verdict{}, fmt.Errorf("judge: no JSON object in model output: %q", text.String())
	}
	var v Verdict
	if err := json.Unmarshal([]byte(m), &v); err != nil {
		return Verdict{}, fmt.Errorf("judge: malformed verdict JSON %q: %w", m, err)
	}
	return normalizeVerdict(v), nil
}

func verdictToolInput(blocks []apiContentText) json.RawMessage {
	for _, b := range blocks {
		if b.Type == "tool_use" && b.Name == "verdict" {
			return b.Input
		}
	}
	return nil
}

func normalizeVerdict(v Verdict) Verdict {
	if v.Confidence == "" {
		v.Confidence = "low"
	}
	// Conservative default: an unrecognized class is treated as not-a-twin rather
	// than risk a false "drift" on a malformed verdict.
	switch v.Class {
	case ClassDrift, ClassContractedTwinOK, ClassFalseAlarm:
	default:
		v.Class = ClassFalseAlarm
	}
	return v
}
