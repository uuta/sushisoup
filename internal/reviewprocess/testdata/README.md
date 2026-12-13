`claude-real-result.jsonl` preserves the type, subtype, error flag and complete
usage object from an actual Claude CLI stream captured on 2026-11-08 with
`--output-format stream-json --verbose`, model `claude-opus-5-5`, effort `low`.
The invocation failed and reported zero tokens. Session IDs, provider messages,
paths and other unrelated fields were removed. This checks the real result
event's field names; it does not establish a successful provider invocation.
Nonzero Claude buckets are exercised separately in the parser test.

`codex-usage.jsonl` is a synthetic bucket fixture using the Codex event names
confirmed by the issue's real `codex exec --json` run on 2026-11-04. Its distinct
values make subtraction and reasoning double counting observable.
