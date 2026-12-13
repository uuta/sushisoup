# Python reference goldens

Source commit: `95c44cafdf4f83128b61f342cf30d8733acb0033`. Generated offline with the installed venv
interpreter; no database or network calls. Files retain exact stdout, including
the final newline. Outputs over 256 KiB retain SHA-256 of exact stdout instead.

Generation: copy a quoted snippet below to `/tmp/reference.py`, then run its
command from the repository root. The JSON argument array records exact argv.
Set `REFERENCE_PYTHON` to the absolute path of the reference checkout's
virtualenv interpreter. The command uses Ruby only to decode argv and launch the reference interpreter
with an isolated environment. Redirect stdout to the named golden (or pipe to
`shasum -a 256` for `.sha256`). No Go output is used to generate fixtures.

## sqlstate_golden_test-1

```python
import json,psycopg.errors as e
print(json.dumps({k:e.lookup(k).__name__ for k in e._sqlcodes if len(k)==5 and e.lookup(k).sqlstate==k}))
```

Arguments (JSON):

```json
null
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' null
```
