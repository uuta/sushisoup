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

## command_text_uuid_golden_test-1

```python
import json,uuid,sys
out=[]
for s in json.loads(sys.argv[1]):
 try: out.append(str(uuid.UUID(s)))
 except ValueError: out.append(None)
print(json.dumps(out))
```

Arguments (JSON):

```json
["[\"8f6e0b3c-1d2a-4e5f-9a7b-0c1d2e3f4a5b\",\"8F6E0B3C-1D2A-4E5F-9A7B-0C1D2E3F4A5B\",\"{8f6e0b3c-1d2a-4e5f-9a7b-0c1d2e3f4a5b}\",\"urn:uuid:8f6e0b3c-1d2a-4e5f-9a7b-0c1d2e3f4a5b\",\"URN:UUID:8f6e0b3c-1d2a-4e5f-9a7b-0c1d2e3f4a5b\",\" f6e0b3c1d2a4e5f9a7b0c1d2e3f4a5b\",\"+0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\"0_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\"_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\"0x_aaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\"urn:aaaaaaaaaaaaaaaauuid:bbbbbbbbbbbbbbbb\",\"１１１１１１１１１１１１１１１１１１１１１１１１１１１１１１１１\"]"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"\[\\\"8f6e0b3c-1d2a-4e5f-9a7b-0c1d2e3f4a5b\\\",\\\"8F6E0B3C-1D2A-4E5F-9A7B-0C1D2E3F4A5B\\\",\\\"\{8f6e0b3c-1d2a-4e5f-9a7b-0c1d2e3f4a5b\}\\\",\\\"urn:uuid:8f6e0b3c-1d2a-4e5f-9a7b-0c1d2e3f4a5b\\\",\\\"URN:UUID:8f6e0b3c-1d2a-4e5f-9a7b-0c1d2e3f4a5b\\\",\\\"\ f6e0b3c1d2a4e5f9a7b0c1d2e3f4a5b\\\",\\\"\+0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\\\",\\\"0_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\\\",\\\"_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\\\",\\\"0x_aaaaaaaaaaaaaaaaaaaaaaaaaaaaa\\\",\\\"urn:aaaaaaaaaaaaaaaauuid:bbbbbbbbbbbbbbbb\\\",\\\"\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\１\\\"\]\"\]
```
