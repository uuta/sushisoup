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

## command_text_every_code_point_golden_test-1

```python
import re,json,base64
word=bytearray(0x110000);space=bytearray(0x110000);letters={}
patterns={ch:re.compile('(?i)'+ch) for ch in 'abcdefghijklmnopqrstuvwxyz'}
for cp in range(0x110000):
 ch=chr(cp);word[cp]=bool(re.fullmatch(r'\w',ch));space[cp]=bool(re.fullmatch(r'\s',ch))
 if re.fullmatch('(?i)[a-z]',ch):
  letters[str(cp)]=next(k for k,v in patterns.items() if v.fullmatch(ch))
print(json.dumps({'word':base64.b64encode(word).decode(),'space':base64.b64encode(space).decode(),'letters':letters}))
```

Arguments (JSON):

```json
null
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' null
```

## review_text_every_code_point_golden_test-1

```python
import base64,json,unicodedata
word=bytearray(0x110000); space=bytearray(0x110000); folds={}
for cp in range(0x110000):
 ch=chr(cp); word[cp]=ch.isalnum() or ch=='_';space[cp]=ch.isspace()
 folded=ch.casefold()
 if folded!=ch: folds[str(cp)]=folded
print(json.dumps({'word':base64.b64encode(word).decode(),'space':base64.b64encode(space).decode(),'folds':folds,'version':unicodedata.unidata_version}))
```

Arguments (JSON):

```json
null
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' null
```

The SHA-256 files hash the complete original JSON stdout (Python ASCII JSON
with insertion order, default spaces, and final newline). Tests reconstruct
those exact bytes from Go's full word/space tables and case-letter mapping.
The review fold/version JSON is a small projection of the Python stdout,
preserving fold insertion order. Its fold mapping is compared separately,
retaining the original allowance for code points unassigned in x/text's Unicode
version; it also supplies the reference folds when reconstructing stdout.
To regenerate the projection, remove only `word` and `space` from the parsed
review output and serialize the remaining object as JSON.
