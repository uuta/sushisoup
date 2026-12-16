package reviewprocess

import (
	"math/big"
	"strconv"

	"github.com/uuta/sushisoup/internal/pyjson"
)

// Usage contains comparable buckets; Reasoning is already included in Output.
type Usage struct {
	InputFresh int64  `json:"input_fresh"`
	CacheRead  int64  `json:"cache_read"`
	CacheWrite int64  `json:"cache_write"`
	Output     int64  `json:"output"`
	Reasoning  *int64 `json:"reasoning"`
}

func parseUsage(engine string, event *pyjson.Object) *Usage {
	switch engine {
	case "agy":
		return parseAgyUsage(event)
	case "opencode":
		return parseOpencodeUsage(event)
	}
	codexBuckets := engine == "codex" || engine == "sakana"
	if !(codexBuckets && event.Get("type") == "turn.completed" || engine == "claude" && event.Get("type") == "result") {
		return nil
	}
	u, ok := event.Get("usage").(*pyjson.Object)
	if !ok {
		return nil
	}
	read := func(key string) (int64, bool) {
		v := u.Get(key)
		if v == nil {
			return 0, true
		}
		n, err := strconv.ParseInt(pyjson.Str(v), 10, 64)
		return n, err == nil && n >= 0
	}
	keys := []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens", "output_tokens"}
	if codexBuckets {
		keys[1], keys[2] = "cached_input_tokens", "cache_write_input_tokens"
	}
	values := [4]int64{}
	for i, key := range keys {
		n, valid := read(key)
		if !valid {
			return nil
		}
		values[i] = n
	}
	result := &Usage{InputFresh: values[0], CacheRead: values[1], CacheWrite: values[2], Output: values[3]}
	if codexBuckets {
		if result.CacheRead > result.InputFresh {
			return nil
		}
		result.InputFresh -= result.CacheRead
		if u.Get("reasoning_output_tokens") != nil {
			n, valid := read("reasoning_output_tokens")
			if !valid || n > result.Output {
				return nil
			}
			result.Reasoning = &n
		}
	}
	return result
}

func parseOpencodeUsage(event *pyjson.Object) *Usage {
	if event.Get("type") != "step_finish" {
		return nil
	}
	part, ok := event.Get("part").(*pyjson.Object)
	if !ok {
		return nil
	}
	tokens, ok := part.Get("tokens").(*pyjson.Object)
	if !ok {
		return nil
	}
	cache, _ := tokens.Get("cache").(*pyjson.Object)
	values := [5]int64{}
	for i, key := range []string{"input", "output", "reasoning", "read", "write"} {
		source := tokens
		if i >= 3 {
			source = cache
		}
		if source == nil || source.Get(key) == nil {
			continue
		}
		n, err := strconv.ParseInt(pyjson.Str(source.Get(key)), 10, 64)
		if err != nil || n < 0 {
			return nil
		}
		values[i] = n
	}
	return &Usage{InputFresh: values[0], Output: values[1] + values[2], Reasoning: &values[2], CacheRead: values[3], CacheWrite: values[4]}
}

func parseAgyUsage(event *pyjson.Object) *Usage {
	if event.Get("event") != "result" {
		return nil
	}
	result, _ := event.Get("result").(*pyjson.Object)
	usage, ok := result.Get("usage").(*pyjson.Object)
	if !ok {
		return nil
	}
	values := [4]int64{}
	for i, key := range []string{"input_tokens", "cache_read_tokens", "output_tokens", "thinking_tokens"} {
		v := usage.Get(key)
		if v == nil {
			continue
		}
		n, ok := v.(*big.Int)
		if !ok || !n.IsInt64() || n.Sign() < 0 {
			return nil
		}
		values[i] = n.Int64()
	}
	if values[3] > values[2] {
		return nil
	}
	return &Usage{InputFresh: values[0], CacheRead: values[1], Output: values[2], Reasoning: &values[3]}
}
