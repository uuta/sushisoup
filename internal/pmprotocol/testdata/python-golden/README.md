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

The two planning goldens were edited by hand for #329: they add the default
contract paragraph, where `{{default_contract}}` stands for
`pmprotocol.DefaultContract()` so its text stays in one asset.

## pm_protocol_golden_test-fix_handoff-false

```python
import json,sys
from app.pm_steps import build_prompt,result_schema
kind=sys.argv[1];value=json.loads(sys.argv[2]);print(json.dumps(dict(prompt=build_prompt(kind,value),schema=json.dumps(result_schema(kind,step_input=value)))))
```

Arguments (JSON):

```json
["fix_handoff","{\"z\": \"日本語\\u001c\", \"a\": {\"y\": 2, \"b\": 1}}"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"fix_handoff\",\"\{\\\"z\\\":\ \\\"\日\本\語\\\\u001c\\\",\ \\\"a\\\":\ \{\\\"y\\\":\ 2,\ \\\"b\\\":\ 1\}\}\"\]
```

## pm_protocol_golden_test-fix_handoff-true

```python
import json,sys
from app.pm_steps import build_prompt,result_schema
kind=sys.argv[1];value=json.loads(sys.argv[2]);print(json.dumps(dict(prompt=build_prompt(kind,value),schema=json.dumps(result_schema(kind,step_input=value)))))
```

Arguments (JSON):

```json
["fix_handoff","{\"z\": \"日本語\\u001c\", \"a\": {\"y\": 2, \"b\": 1}, \"profile_options\": [\"standard/v1\", \"lightweight/v1\"]}"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"fix_handoff\",\"\{\\\"z\\\":\ \\\"\日\本\語\\\\u001c\\\",\ \\\"a\\\":\ \{\\\"y\\\":\ 2,\ \\\"b\\\":\ 1\},\ \\\"profile_options\\\":\ \[\\\"standard/v1\\\",\ \\\"lightweight/v1\\\"\]\}\"\]
```

## pm_protocol_golden_test-planning-false

```python
import json,sys
from app.pm_steps import build_prompt,result_schema
kind=sys.argv[1];value=json.loads(sys.argv[2]);print(json.dumps(dict(prompt=build_prompt(kind,value),schema=json.dumps(result_schema(kind,step_input=value)))))
```

Arguments (JSON):

```json
["planning","{\"z\": \"日本語\\u001c\", \"a\": {\"y\": 2, \"b\": 1}}"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"planning\",\"\{\\\"z\\\":\ \\\"\日\本\語\\\\u001c\\\",\ \\\"a\\\":\ \{\\\"y\\\":\ 2,\ \\\"b\\\":\ 1\}\}\"\]
```

## pm_protocol_golden_test-planning-true

```python
import json,sys
from app.pm_steps import build_prompt,result_schema
kind=sys.argv[1];value=json.loads(sys.argv[2]);print(json.dumps(dict(prompt=build_prompt(kind,value),schema=json.dumps(result_schema(kind,step_input=value)))))
```

Arguments (JSON):

```json
["planning","{\"z\": \"日本語\\u001c\", \"a\": {\"y\": 2, \"b\": 1}, \"profile_options\": [\"standard/v1\", \"lightweight/v1\"]}"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"planning\",\"\{\\\"z\\\":\ \\\"\日\本\語\\\\u001c\\\",\ \\\"a\\\":\ \{\\\"y\\\":\ 2,\ \\\"b\\\":\ 1\},\ \\\"profile_options\\\":\ \[\\\"standard/v1\\\",\ \\\"lightweight/v1\\\"\]\}\"\]
```

## pm_protocol_golden_test-pr_preparation-false

```python
import json,sys
from app.pm_steps import build_prompt,result_schema
kind=sys.argv[1];value=json.loads(sys.argv[2]);print(json.dumps(dict(prompt=build_prompt(kind,value),schema=json.dumps(result_schema(kind,step_input=value)))))
```

Arguments (JSON):

```json
["pr_preparation","{\"z\": \"日本語\\u001c\", \"a\": {\"y\": 2, \"b\": 1}}"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"pr_preparation\",\"\{\\\"z\\\":\ \\\"\日\本\語\\\\u001c\\\",\ \\\"a\\\":\ \{\\\"y\\\":\ 2,\ \\\"b\\\":\ 1\}\}\"\]
```

## pm_protocol_golden_test-pr_preparation-true

```python
import json,sys
from app.pm_steps import build_prompt,result_schema
kind=sys.argv[1];value=json.loads(sys.argv[2]);print(json.dumps(dict(prompt=build_prompt(kind,value),schema=json.dumps(result_schema(kind,step_input=value)))))
```

Arguments (JSON):

```json
["pr_preparation","{\"z\": \"日本語\\u001c\", \"a\": {\"y\": 2, \"b\": 1}, \"profile_options\": [\"standard/v1\", \"lightweight/v1\"]}"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"pr_preparation\",\"\{\\\"z\\\":\ \\\"\日\本\語\\\\u001c\\\",\ \\\"a\\\":\ \{\\\"y\\\":\ 2,\ \\\"b\\\":\ 1\},\ \\\"profile_options\\\":\ \[\\\"standard/v1\\\",\ \\\"lightweight/v1\\\"\]\}\"\]
```

## pm_protocol_golden_test-review_selection-false

```python
import json,sys
from app.pm_steps import build_prompt,result_schema
kind=sys.argv[1];value=json.loads(sys.argv[2]);print(json.dumps(dict(prompt=build_prompt(kind,value),schema=json.dumps(result_schema(kind,step_input=value)))))
```

Arguments (JSON):

```json
["review_selection","{\"z\": \"日本語\\u001c\", \"a\": {\"y\": 2, \"b\": 1}}"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"review_selection\",\"\{\\\"z\\\":\ \\\"\日\本\語\\\\u001c\\\",\ \\\"a\\\":\ \{\\\"y\\\":\ 2,\ \\\"b\\\":\ 1\}\}\"\]
```

## pm_protocol_golden_test-review_selection-true

```python
import json,sys
from app.pm_steps import build_prompt,result_schema
kind=sys.argv[1];value=json.loads(sys.argv[2]);print(json.dumps(dict(prompt=build_prompt(kind,value),schema=json.dumps(result_schema(kind,step_input=value)))))
```

Arguments (JSON):

```json
["review_selection","{\"z\": \"日本語\\u001c\", \"a\": {\"y\": 2, \"b\": 1}, \"profile_options\": [\"standard/v1\", \"lightweight/v1\"]}"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"review_selection\",\"\{\\\"z\\\":\ \\\"\日\本\語\\\\u001c\\\",\ \\\"a\\\":\ \{\\\"y\\\":\ 2,\ \\\"b\\\":\ 1\},\ \\\"profile_options\\\":\ \[\\\"standard/v1\\\",\ \\\"lightweight/v1\\\"\]\}\"\]
```

## pm_protocol_golden_test-triage-false

```python
import json,sys
from app.pm_steps import build_prompt,result_schema
kind=sys.argv[1];value=json.loads(sys.argv[2]);print(json.dumps(dict(prompt=build_prompt(kind,value),schema=json.dumps(result_schema(kind,step_input=value)))))
```

Arguments (JSON):

```json
["triage","{\"z\": \"日本語\\u001c\", \"a\": {\"y\": 2, \"b\": 1}}"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"triage\",\"\{\\\"z\\\":\ \\\"\日\本\語\\\\u001c\\\",\ \\\"a\\\":\ \{\\\"y\\\":\ 2,\ \\\"b\\\":\ 1\}\}\"\]
```

## pm_protocol_golden_test-triage-true

```python
import json,sys
from app.pm_steps import build_prompt,result_schema
kind=sys.argv[1];value=json.loads(sys.argv[2]);print(json.dumps(dict(prompt=build_prompt(kind,value),schema=json.dumps(result_schema(kind,step_input=value)))))
```

Arguments (JSON):

```json
["triage","{\"z\": \"日本語\\u001c\", \"a\": {\"y\": 2, \"b\": 1}, \"profile_options\": [\"standard/v1\", \"lightweight/v1\"]}"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"triage\",\"\{\\\"z\\\":\ \\\"\日\本\語\\\\u001c\\\",\ \\\"a\\\":\ \{\\\"y\\\":\ 2,\ \\\"b\\\":\ 1\},\ \\\"profile_options\\\":\ \[\\\"standard/v1\\\",\ \\\"lightweight/v1\\\"\]\}\"\]
```
