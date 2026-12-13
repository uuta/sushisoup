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

## command_text_remote_and_sensitive_golden_test-1

```python
import json,sys
from app.gh import github_remote_repository
from app.review_profiles import _sensitive
r,s=json.loads(sys.argv[1]);print(json.dumps([[github_remote_repository(x) for x in r],[_sensitive(x) for x in s]]))
```

Arguments (JSON):

```json
["[[\"https://GitHub.com/o/r.git\",\"HTTPS://github.com/o/r\",\"https://github.com:/o/r\",\"https://github.com:443/o/r\",\"https://github.com:0/o/r\",\"https://github.com:٣/o/r\",\"https://user@github.com/o/r\",\"https://github.com/o/r?x=1\",\"https://github.com/o/r#f\",\"https://github.com/o/r/\",\"https://github.com/o/%72\",\"https://github.com/o/\\\\r\",\"ssh://Git@github.com/o/r\",\"git@GitHub.com:o/r\",\"http://github.com/o/r\",\"git://github.com/o/r\",\"https://github.com/o/r \",\"git@github.com:o/r　\",\"git@github.com:o/r\\u000b\",\"https://gİthub.com/o/r\",\"https://[github.com]/o/r\",\" https://github.com/o/r\",\"\\u0001https://github.com/o/r\",\"https://git\\thub.com/o/r\",\"https://git\\r\\nhub.com/o/r\",\"https://github.com/o/r.git.git\",\"https://github.com/o/.git\",\"git@github.com:o/.git\",\"ssh://git@github.com:/o/r\",\"https://github.com/o/r?\",\"https://github.com/o/r#\"],[\"İnstall x\",\"ınstall x\",\"ſecurity\",\"toKen\",\"security日本\",\"日本auth\",\"access　control\",\"authorization\",\"requirementsmore\",\"requirements\",\"docs/readme.md\",\"a-security-b\",\"securityx\",\"runner日本\",\"tokenized\",\"foo_token_bar\"]]"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"\[\[\\\"https://GitHub.com/o/r.git\\\",\\\"HTTPS://github.com/o/r\\\",\\\"https://github.com:/o/r\\\",\\\"https://github.com:443/o/r\\\",\\\"https://github.com:0/o/r\\\",\\\"https://github.com:\٣/o/r\\\",\\\"https://user@github.com/o/r\\\",\\\"https://github.com/o/r\?x\=1\\\",\\\"https://github.com/o/r\#f\\\",\\\"https://github.com/o/r/\\\",\\\"https://github.com/o/\%72\\\",\\\"https://github.com/o/\\\\\\\\r\\\",\\\"ssh://Git@github.com/o/r\\\",\\\"git@GitHub.com:o/r\\\",\\\"http://github.com/o/r\\\",\\\"git://github.com/o/r\\\",\\\"https://github.com/o/r\ \\\",\\\"git@github.com:o/r\　\\\",\\\"git@github.com:o/r\\\\u000b\\\",\\\"https://g\İthub.com/o/r\\\",\\\"https://\[github.com\]/o/r\\\",\\\"\ https://github.com/o/r\\\",\\\"\\\\u0001https://github.com/o/r\\\",\\\"https://git\\\\thub.com/o/r\\\",\\\"https://git\\\\r\\\\nhub.com/o/r\\\",\\\"https://github.com/o/r.git.git\\\",\\\"https://github.com/o/.git\\\",\\\"git@github.com:o/.git\\\",\\\"ssh://git@github.com:/o/r\\\",\\\"https://github.com/o/r\?\\\",\\\"https://github.com/o/r\#\\\"\],\[\\\"\İnstall\ x\\\",\\\"\ınstall\ x\\\",\\\"\ſecurity\\\",\\\"to\Ken\\\",\\\"security\日\本\\\",\\\"\日\本auth\\\",\\\"access\　control\\\",\\\"authorization\\\",\\\"requirementsmore\\\",\\\"requirements\\\",\\\"docs/readme.md\\\",\\\"a-security-b\\\",\\\"securityx\\\",\\\"runner\日\本\\\",\\\"tokenized\\\",\\\"foo_token_bar\\\"\]\]\"\]
```
