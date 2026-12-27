import { afterEach, expect, spyOn, test } from 'bun:test';
import { retryAfterSessionExpiry } from './session.js';

const expired = () => Object.assign(new Error('unauthorized'), { status: 401, sessionExpired: true });
const fetchMock = spyOn(globalThis, 'fetch');
afterEach(() => fetchMock.mockReset());

test('reports a failed renewal as a server error, not as an ended session', async () => {
  fetchMock.mockResolvedValue(new Response(null, { status: 500 }));
  await expect(retryAfterSessionExpiry(undefined, async () => { throw expired(); })).rejects.toMatchObject({ status: 500 });
});

test('reports an unreachable server during renewal as a connection problem', async () => {
  fetchMock.mockRejectedValue(new TypeError('Failed to fetch'));
  await expect(retryAfterSessionExpiry(undefined, async () => { throw expired(); })).rejects.toMatchObject({ status: 0 });
});

test('reports a rejected renewal as an ended session', async () => {
  fetchMock.mockResolvedValue(new Response(null, { status: 401 }));
  await expect(retryAfterSessionExpiry(undefined, async () => { throw expired(); })).rejects.toMatchObject({ status: 401 });
});

// 409 means that the token was already replaced and the session goes on. The
// status must not reach a caller, because those read a 409 as a name conflict.
test.each([409, 403])('does not report a renewal answered with %d as an ended session', async (status) => {
  fetchMock.mockImplementation(async () => new Response(null, { status }));
  await expect(retryAfterSessionExpiry(undefined, async () => { throw expired(); })).rejects.toMatchObject({ status: 503 });
});
