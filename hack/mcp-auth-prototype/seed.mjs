import assert from 'node:assert/strict';
import * as fs from 'node:fs';

const [hubUrl, devTokenFile, outChatPathFile] = process.argv.slice(2);
assert.ok(hubUrl && devTokenFile && outChatPathFile, 'usage: seed.mjs <hubUrl> <devTokenFile> <outChatPathFile>');

const devToken = fs.readFileSync(devTokenFile, 'utf8').trim();

async function devAuthCookie() {
  const launch = await fetch(`${hubUrl}/auth/dev-launch`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${devToken}`, Accept: 'application/json' },
  });
  const launchText = await launch.text();
  assert.equal(launch.status, 200, `dev-launch failed: ${launchText}`);
  const { signInPath } = JSON.parse(launchText);
  const signIn = await fetch(`${hubUrl}${signInPath}`, { redirect: 'manual' });
  const setCookies = typeof signIn.headers.getSetCookie === 'function' ? signIn.headers.getSetCookie() : [];
  const cookie = setCookies.map((c) => c.split(';', 1)[0]).join('; ');
  assert.ok(cookie.includes('scion_sess='), `no scion_sess cookie from ${signInPath}`);
  return cookie;
}

async function api(cookie, method, relPath, bodyObj) {
  const headers = { Accept: 'application/json', Cookie: cookie, Origin: hubUrl };
  let body;
  if (bodyObj !== undefined) {
    headers['Content-Type'] = 'application/json';
    body = JSON.stringify(bodyObj);
  }
  const res = await fetch(`${hubUrl}${relPath}`, { method, headers, body });
  const text = await res.text();
  let json = null;
  try {
    json = text ? JSON.parse(text) : null;
  } catch {
    // ignore non-JSON body
  }
  return { status: res.status, json, text };
}

async function main() {
  const cookie = await devAuthCookie();

  // Create fictional scratch project without starting any agents or harnesses.
  const projRes = await api(cookie, 'POST', '/api/v1/projects', {
    name: 'Platform project',
    slug: 'platform-mcp-ux',
  });
  assert.ok(projRes.status === 200 || projRes.status === 201, `project: ${projRes.text}`);
  const project = projRes.json.project || projRes.json;

  // Create #release-planning native chat thread (no real agent launched).
  const topicRes = await api(cookie, 'POST', `/api/v1/chat/spaces/${project.id}/threads`, {
    name: 'release-planning',
  });
  assert.ok(topicRes.status === 200 || topicRes.status === 201, `topic: ${topicRes.text}`);
  const topic = topicRes.json.thread || topicRes.json;

  // Seed Pat's opening user prompt matching Journey 01.
  const msgRes = await api(
    cookie,
    'POST',
    `/api/v1/chat/conversations/${encodeURIComponent(topic.id)}/messages`,
    {
      content: 'Summarize the open pull requests for our release.',
    },
  );
  assert.ok(msgRes.status === 200 || msgRes.status === 201, `message: ${msgRes.text}`);

  const chatPath = `/chat/space/${project.id}/thread/${topic.id}`;
  fs.writeFileSync(outChatPathFile, `${chatPath}\n`);
  console.log(JSON.stringify({ projectId: project.id, topicId: topic.id, chatPath }, null, 2));
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
