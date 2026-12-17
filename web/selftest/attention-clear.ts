import { expect, type APIRequestContext } from "@playwright/test";

// A keyed attention clear, the way every production surface sends one (#8503):
// the daemon refuses a clear that does not name the request it retires, so read
// the request's set_at off the snapshot and send it. A session with no request
// has nothing to clear and sends nothing — the shape `af sessions attention
// --clear`, the web chip × and the TUI `!` share. With `expectRequest`, a quiet
// row fails the spec instead, for the call sites whose next assertion depends on
// the clear having happened.
export async function clearAttention(
  request: APIRequestContext,
  id: string,
  opts: { expectRequest?: boolean } = {},
): Promise<void> {
  const snapshot = await (await request.post("/v1/Snapshot", { data: {} })).json();
  const setAt: string | undefined = snapshot.data.instances.find((s: { id: string }) => s.id === id)?.attention?.set_at;
  if (!setAt) {
    expect(opts.expectRequest ?? false, `session ${id} has a request to clear`).toBe(false);
    return;
  }
  const res = await (await request.post("/v1/SetAttention", { data: { id, clear: true, set_at: setAt } })).json();
  expect(res.error, "the keyed clear is accepted").toBeFalsy();
}
