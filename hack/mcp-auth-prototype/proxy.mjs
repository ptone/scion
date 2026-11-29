import * as fs from 'node:fs';
import * as http from 'node:http';

const LISTEN_PORT = Number(process.env.LISTEN_PORT || 18480);
const UPSTREAM_PORT = Number(process.env.UPSTREAM_PORT || 18481);
const DEV_TOKEN_FILE = process.env.DEV_TOKEN_FILE;
const DEFAULT_CHAT_PATH_FILE = process.env.DEFAULT_CHAT_PATH_FILE;

function readDevToken() {
  return fs.readFileSync(DEV_TOKEN_FILE, 'utf8').trim();
}

function readDefaultChatPath() {
  try {
    return fs.readFileSync(DEFAULT_CHAT_PATH_FILE, 'utf8').trim() || '/';
  } catch {
    return '/';
  }
}

function escapeHtml(s) {
  return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
}

// Mints a fresh single-use dev-signin code and exchanges it server-side for a
// brand-new scion_sess cookie. Never caches or reuses a code, and rewrites
// SameSite=Strict -> SameSite=Lax so cross-site links land signed in on the
// first navigation without redirect loops.
async function mintFreshSessionCookies() {
  const launchRes = await fetch(`http://127.0.0.1:${UPSTREAM_PORT}/auth/dev-launch`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${readDevToken()}`,
      Accept: 'application/json',
    },
  });
  const launchText = await launchRes.text();
  if (launchRes.status !== 200) {
    throw new Error(`dev-launch ${launchRes.status}: ${launchText}`);
  }
  const { signInPath } = JSON.parse(launchText);
  const signInRes = await fetch(`http://127.0.0.1:${UPSTREAM_PORT}${signInPath}`, {
    method: 'GET',
    redirect: 'manual',
  });
  if (signInRes.status !== 303 && signInRes.status !== 302) {
    throw new Error(`dev-signin ${signInRes.status}: ${await signInRes.text()}`);
  }
  const rawCookies =
    typeof signInRes.headers.getSetCookie === 'function' ? signInRes.headers.getSetCookie() : [];
  if (rawCookies.length === 0) {
    throw new Error('dev-signin returned no Set-Cookie');
  }
  return rawCookies.map((c) => c.replace(/;\s*SameSite=Strict/gi, '; SameSite=Lax'));
}

async function sendAutoSignIn(res, targetPath) {
  const cookies = await mintFreshSessionCookies();
  const safeTarget =
    typeof targetPath === 'string' && targetPath.startsWith('/') && !targetPath.startsWith('//')
      ? targetPath
      : readDefaultChatPath();
  const html = `<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=${escapeHtml(safeTarget)}"></head><body><script>location.replace(${JSON.stringify(safeTarget)});</script><p>Signing in to scratch prototype… <a href="${escapeHtml(safeTarget)}">Continue</a></p></body></html>`;
  res.writeHead(200, {
    'Content-Type': 'text/html; charset=utf-8',
    'Cache-Control': 'no-store',
    'Set-Cookie': cookies,
  });
  res.end(html);
}

const server = http.createServer(async (req, res) => {
  const url = new URL(req.url || '/', `http://127.0.0.1:${LISTEN_PORT}`);

  if (url.pathname === '/prototype-info' || url.pathname === '/prototype-info/') {
    const chatPath = readDefaultChatPath();
    const html = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>MCP Authorization UX Prototype — Scratch Hub Info</title>
<style>
  body { font-family: system-ui, -apple-system, sans-serif; max-width: 760px; margin: 2rem auto; padding: 0 1rem; color: #1e293b; background: #f8fafc; line-height: 1.55; }
  .card { background: #fff; border: 1px solid #cbd5e1; border-radius: 10px; padding: 1.25rem 1.5rem; margin: 1rem 0; }
  code, pre { font-family: ui-monospace, monospace; background: #f1f5f9; padding: 0.15rem 0.35rem; border-radius: 4px; }
  pre { padding: 0.75rem 1rem; overflow-x: auto; }
  .badge { display: inline-block; background: #fef3c7; color: #92400e; padding: 0.2rem 0.6rem; border-radius: 999px; font-size: 0.8rem; font-weight: 600; }
</style>
</head>
<body>
  <span class="badge">Prototype · Simulated Authorization Only</span>
  <h1>MCP Client Authorization UX Prototype</h1>
  <div class="card">
    <p><strong>Open via <code>scion tunnel</code></strong> (required for the full Scion SPA, History API routes, and SSE):</p>
    <pre>scion tunnel mcp-auth-ux-proto-dev --port ${LISTEN_PORT} --local-port ${LISTEN_PORT}</pre>
    <ul>
      <li><strong>Chat entry (#release-planning):</strong> <code>http://127.0.0.1:${LISTEN_PORT}/</code> (auto-signed-in -> <code>${escapeHtml(chatPath)}</code>)</li>
      <li><strong>Private review view:</strong> <code>http://127.0.0.1:${LISTEN_PORT}/prototype/mcp-auth/review</code></li>
      <li><strong>Template setup entry:</strong> <code>http://127.0.0.1:${LISTEN_PORT}/prototype/mcp-auth/template</code></li>
    </ul>
  </div>
  <p>No real OAuth credentials, provider callbacks, or agent starts/restarts exist in this prototype.</p>
</body>
</html>`;
    res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' });
    res.end(html);
    return;
  }

  const cookie = req.headers.cookie || '';
  const hasSess = /(?:^|;\s*)scion_sess=/.test(cookie);
  const acceptHtml = (req.headers.accept || '').includes('text/html');
  const isLoginOrDevSignIn =
    req.method === 'GET' &&
    (url.pathname === '/auth/dev-signin' ||
      url.pathname === '/auth/login' ||
      url.pathname === '/login');
  const isUnauthHtmlNav =
    req.method === 'GET' &&
    !hasSess &&
    acceptHtml &&
    !url.pathname.startsWith('/auth/') &&
    !url.pathname.startsWith('/api/') &&
    !url.pathname.startsWith('/assets/');

  if (isLoginOrDevSignIn || isUnauthHtmlNav) {
    try {
      const nextParam = url.searchParams.get('next');
      const target =
        isLoginOrDevSignIn || url.pathname === '/'
          ? nextParam && nextParam.startsWith('/') && !nextParam.startsWith('//')
            ? nextParam
            : readDefaultChatPath()
          : `${url.pathname}${url.search}`;
      await sendAutoSignIn(res, target);
      return;
    } catch (err) {
      res.writeHead(502, { 'Content-Type': 'text/plain' });
      res.end(`Auto dev-login failed: ${err.message}`);
      return;
    }
  }

  // Redirect signed-in root visits directly to #release-planning so reviewers
  // always land on the prototype chat entry.
  if (req.method === 'GET' && url.pathname === '/' && acceptHtml && hasSess) {
    res.writeHead(302, { Location: readDefaultChatPath(), 'Cache-Control': 'no-store' });
    res.end();
    return;
  }

  // Transparent streaming reverse proxy to upstream scratch Hub (supports SSE).
  const headers = { ...req.headers, host: `127.0.0.1:${UPSTREAM_PORT}` };
  if (headers.origin) headers.origin = `http://127.0.0.1:${UPSTREAM_PORT}`;
  if (headers.referer) {
    headers.referer = headers.referer.replace(
      /^https?:\/\/[^/]+/,
      `http://127.0.0.1:${UPSTREAM_PORT}`,
    );
  }
  const upReq = http.request(
    {
      hostname: '127.0.0.1',
      port: UPSTREAM_PORT,
      path: req.url,
      method: req.method,
      headers,
    },
    async (upRes) => {
      const loc = upRes.headers.location || '';
      if (
        req.method === 'GET' &&
        acceptHtml &&
        (upRes.statusCode === 302 || upRes.statusCode === 303 || upRes.statusCode === 307) &&
        (loc === '/login' ||
          loc.startsWith('/login?') ||
          loc === '/auth/login' ||
          loc.startsWith('/auth/login?'))
      ) {
        upRes.resume();
        try {
          await sendAutoSignIn(
            res,
            url.pathname === '/' ? readDefaultChatPath() : `${url.pathname}${url.search}`,
          );
        } catch (err) {
          res.writeHead(502, { 'Content-Type': 'text/plain' });
          res.end(`Auto dev-login failed: ${err.message}`);
        }
        return;
      }
      const respHeaders = { ...upRes.headers };
      if (respHeaders.location && respHeaders.location.startsWith(`http://127.0.0.1:${UPSTREAM_PORT}`)) {
        respHeaders.location = respHeaders.location.slice(`http://127.0.0.1:${UPSTREAM_PORT}`.length) || '/';
      }
      res.writeHead(upRes.statusCode || 502, respHeaders);
      if (typeof res.flushHeaders === 'function') res.flushHeaders();
      upRes.pipe(res);
    },
  );
  upReq.on('error', (err) => {
    if (!res.headersSent) {
      res.writeHead(502, { 'Content-Type': 'text/plain' });
    }
    res.end(`Upstream error: ${err.message}`);
  });
  req.pipe(upReq);
});

server.listen(LISTEN_PORT, '127.0.0.1', () => {
  console.log(`MCP Auth UX prototype proxy listening on http://127.0.0.1:${LISTEN_PORT} -> 127.0.0.1:${UPSTREAM_PORT}`);
});
