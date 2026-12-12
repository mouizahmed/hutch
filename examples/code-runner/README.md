# Run untrusted code

[`server.mjs`](server.mjs) is a small HTTP service that runs code it doesn't trust. Each request gets a new box, runs the code there, returns its output and removes the box. It uses only Node's standard library and Hutch's `/v1` API.

## Run it

Make a token that can create boxes and run commands in them, and nothing else:

```sh
hutch api status                      # the API's address, like 100.90.31.22:7420
hutch api token create code-runner --scopes boxes:write,exec --ttl 720h
```

Start the service with that address and token (Node 18 or later):

```sh
HUTCH_API_URL=http://100.90.31.22:7420 HUTCH_API_TOKEN=ht_... node server.mjs
```

Send it code as `node` or `sh`:

```sh
curl -s localhost:8080/run -d '{"language": "node", "code": "console.log(6 * 7)"}'
# {"box":"box-84ddd4f1","exit_code":0,"timed_out":false,"stdout":"42\n","stderr":""}

curl -s localhost:8080/run -d '{"language": "sh", "code": "curl -sS -m 5 https://example.com"}'
# exit_code is not 0: the request fails
```

`hutch ls` doesn't list the box afterwards. Creating a box waits until the machine has room for one, so a full machine makes requests slow rather than failing them.

## The isolation settings

For each run, the service:

1. Creates a box with `POST /v1/boxes` and `{"egress": "deny", "ttl": "10m"}`.
   - `egress: deny` drops the box's direct outbound traffic, and the HTTPS proxy lets it reach no domains. Private networks, the machine and other boxes are blocked whatever the egress setting.
   - `ttl` is the backstop: if the service dies mid-run, the lead still removes the box, running or asleep, with its snapshots, after ten minutes.
   - The box is a fork of the machine's default template at its size. Asking for another size makes the box cold boot to resize.
2. Runs the code with `POST /v1/boxes/{id}/exec`: the program goes in on `stdin`, never into a shell string, with `argv` like `["node", "-"]`, a `timeout` of 30 seconds, and the box's unprivileged `dev` user.
3. Removes the box with `DELETE /v1/boxes/{id}?force=true` whether the run worked or not.

The service also caps the code it accepts at 256 KiB and the output it returns at 64 KiB per stream. The token's scopes, `boxes:write` and `exec`, let it create, use and remove boxes but not read your config, logins or projects.

[`POST /v1/run`](../../docs/api-and-mcp.md) does the same three steps in one call: `{"command": "...", "egress": "deny", "files": {...}}`. It gives the box a TTL of the command's timeout plus 15 minutes. Use the steps above when you want to choose the TTL, or to run more than one command in the box.

## Not yet isolated: logins

A box made through `/v1` is granted every login on the machine, and `egress: deny` still lets it reach those logins' hosts through the proxy. So code in the box can call GitHub, Anthropic or OpenAI as you: `gh api user` prints your GitHub login. Until `/v1` can create a box with no logins (HUTCH-190), run this service only on a machine with no logins (`hutch auth` lists them), or one whose logins you accept untrusted code using.
