package reviewprocess

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestUsageStreams(t *testing.T) {
	for _, tc := range []struct {
		engine, file string
		want         Usage
	}{
		{"codex", "codex-usage.jsonl", Usage{InputFresh: 40, CacheRead: 80, CacheWrite: 7, Output: 30, Reasoning: usageInt(12)}},
		{"claude", "claude-real-result.jsonl", Usage{}},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			raw, err := os.ReadFile("testdata/" + tc.file)
			require.NoError(t, err)
			var got []Usage
			p := eventResult{engine: tc.engine, onUsage: func(u Usage) { got = append(got, u) }}
			_, err = p.accept(raw)
			require.NoError(t, err)
			require.Equal(t, []Usage{tc.want}, got)
		})
	}
	for _, raw := range []string{
		`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":40,"cache_read_input_tokens":80,"cache_creation_input_tokens":7,"output_tokens":30}}`,
		`{"type":"result","is_error":true,"usage":{"input_tokens":40,"cache_read_input_tokens":80,"cache_creation_input_tokens":7,"output_tokens":30}}`,
	} {
		p := eventResult{engine: "claude", onUsage: func(u Usage) { require.Equal(t, Usage{InputFresh: 40, CacheRead: 80, CacheWrite: 7, Output: 30}, u) }}
		_, err := p.accept([]byte(raw))
		require.NoError(t, err)
	}
}

func usageInt(n int64) *int64 { return &n }

func TestUsageAbsentOrInvalidDoesNotFailStream(t *testing.T) {
	for _, usage := range []string{"", `,"usage":null`, `,"usage":{"input_tokens":"bad"}`, `,"usage":{"input_tokens":2,"cached_input_tokens":3}`, `,"usage":{"output_tokens":1,"reasoning_output_tokens":2}`} {
		p := eventResult{engine: "codex", onUsage: func(Usage) { t.Fatal("invalid or missing usage must be ignored") }}
		_, err := p.accept([]byte(`{"type":"turn.completed"` + usage + `}`))
		require.NoError(t, err)
		require.Equal(t, 1, p.terminal)
	}
}

func TestStreamWithoutUsageCompletes(t *testing.T) {
	o := modelOptions(t, "clean")
	o.OnUsage = func(Usage) { t.Fatal("stream without usage invoked callback") }
	result, err := new(Runner).Run(o)
	require.NoError(t, err)
	require.NotNil(t, result)
}

func TestAgyUsageStream(t *testing.T) {
	raw, err := os.ReadFile("testdata/agy-review.jsonl")
	require.NoError(t, err)
	// Use the recorded event sequence and also exercise reasoning inside output.
	for _, thinking := range []int64{0, 13} {
		stream := string(raw)
		if thinking != 0 {
			stream = strings.Replace(stream, `"output_tokens":58,"thinking_tokens":0`, `"output_tokens":58,"thinking_tokens":13`, 1)
		}
		var got []Usage
		p := eventResult{engine: "agy", onUsage: func(u Usage) { got = append(got, u) },
			validate: func(result any) error {
				require.True(t, pyjson.Equal(pyjson.O("ok", true), result))
				return nil
			}}
		for _, line := range strings.Split(strings.TrimSpace(stream), "\n") {
			_, err = p.accept([]byte(line))
			require.NoError(t, err)
		}
		result, err := p.finish(0)
		require.NoError(t, err)
		require.True(t, pyjson.Equal(pyjson.O("ok", true), result))
		require.Equal(t, []Usage{{InputFresh: 19787, CacheRead: 8192, Output: 58, Reasoning: &thinking}}, got)
	}
}

func TestAgyUsageAbsentOrInvalid(t *testing.T) {
	for _, field := range []string{
		"", `,"usage":null`, `,"usage":{"input_tokens":"2"}`,
		`,"usage":{"output_tokens":1,"thinking_tokens":2}`,
		`,"usage":{"cache_read_tokens":-1}`, `,"usage":{"output_tokens":2.5}`,
		`,"usage":{"output_tokens":9223372036854775808}`,
	} {
		p := eventResult{engine: "agy", onUsage: func(Usage) { t.Fatal("invalid or missing usage must be ignored") }}
		_, err := p.accept([]byte(`{"event":"result","result":{"status":"SUCCESS"` + field + `}}`))
		require.NoError(t, err)
		require.Equal(t, 1, p.terminal)
	}
	p := eventResult{engine: "agy", onUsage: func(u Usage) { require.Equal(t, Usage{CacheRead: 10, Reasoning: usageInt(0)}, u) }}
	_, err := p.accept([]byte(`{"event":"result","result":{"status":"SUCCESS","usage":{"input_tokens":null,"cache_read_tokens":10}}}`))
	require.NoError(t, err)
}

func TestAgyDuplicateTerminalDoesNotPublishUsage(t *testing.T) {
	var got []Usage
	p := eventResult{engine: "agy", onUsage: func(u Usage) { got = append(got, u) }}
	for _, line := range []string{
		`{"event":"result","result":{"status":"SUCCESS","usage":{"input_tokens":100}}}`,
		`{"event":"result","result":{"status":"SUCCESS","usage":{"input_tokens":200}}}`,
	} {
		_, err := p.accept([]byte(line))
		require.NoError(t, err)
	}
	_, err := p.finish(0)
	require.Equal(t, "missing_or_duplicate_terminal", codeOf(err))
	require.Equal(t, []Usage{{InputFresh: 100, Reasoning: usageInt(0)}}, got)
}
