package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fakeDoer struct {
	status int
	body   string
	calls  int
	sent   map[string]any
}

func (f *fakeDoer) Do(req *http.Request) (*http.Response, error) {
	f.calls++
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(b, &f.sent)
	}
	// Verify the request is shaped right while we're here.
	if req.Header.Get("x-api-key") == "" {
		return nil, io.ErrUnexpectedEOF
	}
	return &http.Response{
		StatusCode: f.status,
		Body:       io.NopCloser(strings.NewReader(f.body)),
		Header:     http.Header{},
	}, nil
}

func newTestJudge(t *testing.T, fd *fakeDoer) *Judge {
	t.Helper()
	return &Judge{model: "claude-opus-5-5", apiKey: "test-key", cacheDir: t.TempDir(), http: fd}
}

const okBody = `{"content":[{"type":"text","text":"{\"class\": \"drift\", \"confidence\": \"high\", \"reason\": \"Both resolve a session's worktree.\"}"}]}`

func TestJudgePairParsesVerdict(t *testing.T) {
	fd := &fakeDoer{status: 200, body: okBody}
	j := newTestJudge(t, fd)
	v, err := j.JudgePair(context.Background(), PairInput{AKey: "a.ts::f", ASource: "x", BKey: "b.ts::g", BSource: "y"})
	if err != nil {
		t.Fatalf("JudgePair: %v", err)
	}
	if v.Class != "drift" || !v.IsTwin() || !v.IsDrift() || v.Confidence != "high" {
		t.Errorf("unexpected verdict: %+v", v)
	}
	if v.Cached {
		t.Error("first call should not be cached")
	}
}

func TestJudgePairCaches(t *testing.T) {
	fd := &fakeDoer{status: 200, body: okBody}
	j := newTestJudge(t, fd)
	in := PairInput{AKey: "a.ts::f", ASource: "x", BKey: "b.ts::g", BSource: "y"}
	if _, err := j.JudgePair(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	v2, err := j.JudgePair(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if fd.calls != 1 {
		t.Errorf("expected 1 API call (second served from cache), got %d", fd.calls)
	}
	if !v2.Cached {
		t.Error("second call should be cache-served")
	}
}

func TestJudgePairAPIError(t *testing.T) {
	fd := &fakeDoer{status: 401, body: `{"error":{"type":"authentication_error","message":"invalid x-api-key"}}`}
	j := newTestJudge(t, fd)
	_, err := j.JudgePair(context.Background(), PairInput{AKey: "a", ASource: "x", BKey: "b", BSource: "y"})
	if err == nil || !strings.Contains(err.Error(), "invalid x-api-key") {
		t.Errorf("expected surfaced API error, got %v", err)
	}
}

func TestParseVerdictToleratesProse(t *testing.T) {
	blocks := []apiContentText{
		{Type: "text", Text: "Here is my judgment:\n{\"class\": \"false-alarm\", \"confidence\": \"medium\", \"reason\": \"insert vs update.\"}\nDone."},
	}
	v, err := parseVerdict(blocks)
	if err != nil {
		t.Fatal(err)
	}
	if v.IsTwin() || v.Confidence != "medium" {
		t.Errorf("unexpected: %+v", v)
	}
}

// An unrecognized class is conservatively treated as false-alarm.
func TestParseVerdictUnknownClass(t *testing.T) {
	v, err := parseVerdict([]apiContentText{{Type: "text", Text: `{"class":"maybe","confidence":"low","reason":"unsure"}`}})
	if err != nil {
		t.Fatal(err)
	}
	if v.Class != "false-alarm" || v.IsTwin() {
		t.Errorf("unknown class should default to false-alarm, got %+v", v)
	}
}

func TestParseVerdictNoJSON(t *testing.T) {
	if _, err := parseVerdict([]apiContentText{{Type: "text", Text: "I cannot decide."}}); err == nil {
		t.Error("expected error when no JSON object present")
	}
}

func TestCacheKeyVariesByModelAndSource(t *testing.T) {
	j := &Judge{model: "claude-opus-5-5"}
	base := PairInput{AKey: "a", ASource: "x", BKey: "b", BSource: "y"}
	k1 := j.cacheKey(base)
	j2 := &Judge{model: "claude-haiku-5-5"}
	if j2.cacheKey(base) == k1 {
		t.Error("model change should change cache key")
	}
	changed := base
	changed.ASource = "x2"
	if j.cacheKey(changed) == k1 {
		t.Error("source change should change cache key")
	}
}

const toolBody = `{"stop_reason":"tool_use","content":[{"type":"thinking","thinking":""},{"type":"tool_use","name":"verdict","input":{"class":"contracted-twin-ok","confidence":"medium","reason":"B wraps A."}}]}`

func TestOpusGetsAStrictAutoToolAtLowEffort(t *testing.T) {
	fd := &fakeDoer{status: 200, body: toolBody}
	j := newTestJudge(t, fd)
	v, err := j.JudgePair(context.Background(), PairInput{AKey: "a", ASource: "x", BKey: "b", BSource: "y"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Class != ClassContractedTwinOK || v.Confidence != "medium" {
		t.Errorf("verdict from tool_use: %+v", v)
	}
	if tc := fd.sent["tool_choice"].(map[string]any); tc["type"] != "auto" {
		t.Errorf("tool_choice = %v, want auto (Opus 5.5 rejects a forced tool)", tc)
	}
	if oc, _ := fd.sent["output_config"].(map[string]any); oc["effort"] != "low" {
		t.Errorf("output_config = %v", fd.sent["output_config"])
	}
	tool := fd.sent["tools"].([]any)[0].(map[string]any)
	if tool["strict"] != true {
		t.Error("verdict tool should be strict")
	}
	sys := fd.sent["system"].([]any)[0].(map[string]any)
	if sys["cache_control"] == nil || !strings.Contains(sys["text"].(string), "calling the verdict tool") {
		t.Errorf("system block = %v", sys)
	}
}

func TestHaikuKeepsTheForcedTool(t *testing.T) {
	fd := &fakeDoer{status: 200, body: toolBody}
	j := newTestJudge(t, fd)
	j.model = "claude-haiku-5-5"
	if _, err := j.JudgePair(context.Background(), PairInput{AKey: "a", ASource: "x", BKey: "b", BSource: "y"}); err != nil {
		t.Fatal(err)
	}
	if tc := fd.sent["tool_choice"].(map[string]any); tc["type"] != "tool" || tc["name"] != "verdict" {
		t.Errorf("tool_choice = %v", tc)
	}
	if _, ok := fd.sent["output_config"]; ok {
		t.Error("forced tool path should not set output_config")
	}
}

func TestRefusalIsAnErrorNotACachedVerdict(t *testing.T) {
	fd := &fakeDoer{status: 200, body: `{"stop_reason":"refusal","content":[]}`}
	j := newTestJudge(t, fd)
	in := PairInput{AKey: "a", ASource: "x", BKey: "b", BSource: "y"}
	if _, err := j.JudgePair(context.Background(), in); err == nil || !strings.Contains(err.Error(), "declined") {
		t.Fatalf("err = %v, want a refusal error", err)
	}
	if _, ok := j.readCache(j.cacheKey(in)); ok {
		t.Error("a refusal must not be cached")
	}
}
