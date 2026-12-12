// A service that runs code it doesn't trust: each request gets a new Hutch box
// with egress denied and a short TTL, runs the code there, returns its output,
// and removes the box. Node's standard library only.
//
//   HUTCH_API_URL=http://machine:7420 HUTCH_API_TOKEN=ht_... node server.mjs
//   curl -s localhost:8080/run -d '{"language":"node","code":"console.log(1+1)"}'

import { createServer } from 'node:http';

const api = (process.env.HUTCH_API_URL ?? '').replace(/\/+$/, '');
const token = process.env.HUTCH_API_TOKEN ?? '';
const port = Number(process.env.PORT ?? 8080);
if (!api || !token) {
  console.error('set HUTCH_API_URL and HUTCH_API_TOKEN');
  process.exit(1);
}

// The isolation settings for one run.
const box = {
  egress: 'deny', // no direct outbound traffic; the proxy allows no domains
  credentials: [], // no logins, so the code can't act as the operator's accounts
  ttl: '10m', // the lead removes the box even if this service dies mid-run
  // No size: a fork of the default template starts warm. Another size
  // reserves the template's size anyway and adds a cold boot to resize.
};
const runTimeout = 30; // seconds before the code is killed
const maxCode = 256 * 1024; // bytes of code accepted per request
const maxOutput = 64 * 1024; // characters of stdout and stderr returned

// How each language reads a program from stdin. Code runs as the box's
// unprivileged dev user, never through a shell string built from it.
const languages = {
  node: ['node', '-'],
  sh: ['sh', '-s'],
};

async function hutch(method, path, body) {
  const res = await fetch(api + path, {
    method,
    headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
    signal: AbortSignal.timeout(5 * 60 * 1000),
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(`${method} ${path}: ${res.status} ${data.error ?? ''}`.trim());
  return data;
}

async function run(language, code) {
  const created = await hutch('POST', '/v1/boxes', box);
  try {
    const out = await hutch('POST', `/v1/boxes/${created.id}/exec`, {
      argv: languages[language],
      stdin: code,
      dir: '/tmp',
      timeout: runTimeout,
    });
    return {
      box: created.id,
      exit_code: out.exit_code,
      timed_out: out.timed_out,
      stdout: out.stdout.slice(0, maxOutput),
      stderr: out.stderr.slice(0, maxOutput),
    };
  } finally {
    // force: the box is thrown away, so unpushed work in it doesn't matter.
    await hutch('DELETE', `/v1/boxes/${created.id}?force=true`).catch(err =>
      console.error(`removing ${created.id}: ${err.message} (its ttl removes it later)`),
    );
  }
}

function reply(res, status, body) {
  res.writeHead(status, { 'content-type': 'application/json' });
  res.end(JSON.stringify(body) + '\n');
}

createServer(async (req, res) => {
  if (req.method !== 'POST' || req.url !== '/run') return reply(res, 404, { error: 'POST /run' });
  let size = 0;
  const chunks = [];
  for await (const chunk of req) {
    size += chunk.length;
    if (size > maxCode) return reply(res, 413, { error: `code is over ${maxCode} bytes` });
    chunks.push(chunk);
  }
  let language, code;
  try {
    ({ language, code } = JSON.parse(Buffer.concat(chunks).toString('utf8')));
  } catch {
    return reply(res, 400, { error: 'body must be JSON: {"language": "node" or "sh", "code": "..."}' });
  }
  if (!Object.hasOwn(languages, language) || typeof code !== 'string') {
    return reply(res, 400, { error: `language must be one of ${Object.keys(languages).join(', ')}, and code a string` });
  }
  try {
    reply(res, 200, await run(language, code));
  } catch (err) {
    console.error(err);
    reply(res, 502, { error: err.message });
  }
}).listen(port, () => console.log(`code runner on :${port}`));
