import { afterEach, expect, test, vi } from "vitest";
import { apiURL, denied, get, readScorecard } from "./api";
import { postOwnerAction } from "./owner";

afterEach(() => vi.unstubAllGlobals());

test("same-origin transport supports an unprompted read and scoped Mini App URLs", async () => {
  const send = vi.fn().mockResolvedValue({ ok: true, json: () => ({}) });
  vi.stubGlobal("fetch", send);
  await get({ mini: false, mode: "", headers: {} }, "state");
  expect(send).toHaveBeenCalledWith(
    "/api/state",
    expect.objectContaining({ credentials: "same-origin", headers: {} }),
  );
  const signal = new AbortController().signal;
  const connection = { mini: true, mode: "live", headers: {} } as const;
  await readScorecard(connection, 1000, "all", signal);
  const [path, options] = send.mock.calls[1];
  const url = new URL(path, "https://example.test");
  expect(url.pathname).toBe("/miniapp/api/scorecard");
  expect(Object.fromEntries(url.searchParams)).toEqual({
    mode: "live",
    at: new Date(1000).toISOString(),
    window: "all",
  });
  expect(options).toMatchObject({ signal, credentials: "same-origin" });
  expect(apiURL({ ...connection, mini: false }, "events")).toBe("/api/events?mode=live");
  await postOwnerAction("answer", {}, true, {}, true);
  expect(send).toHaveBeenLastCalledWith(
    "/miniapp/api/answer?mode=demo",
    expect.objectContaining({ credentials: "same-origin" }),
  );
});

test.each([401, 403, 503])(
  "state HTTP %i distinguishes sign-in from a service failure",
  async (status) => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue({ ok: false, status }));
    const error = await get({ mini: false, mode: "live", headers: {} }, "state").catch(
      (e: unknown) => e,
    );
    expect(denied(error)).toBe(status !== 503);
  },
);
