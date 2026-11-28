// How a relay error routes the page: M11-D29 made a failed store read report
// `unavailable` (no answer about the key) instead of `revoked`/`denied`, so the
// page must retry it rather than dead-end on a transient store blip.
import { describe, expect, it } from "vitest";

import { errorAction } from "../src/views/errors";

describe("errorAction", () => {
  it("retries a store blip (unavailable) instead of dead-ending", () => {
    expect(errorAction("unavailable", true)).toBe("retry");
    expect(errorAction("unavailable", false)).toBe("retry");
  });

  it("stops on revoked — the browser was removed from the room", () => {
    expect(errorAction("revoked", true)).toBe("revoked");
    expect(errorAction("revoked", false)).toBe("revoked");
  });

  it("denied pairs when there is a pairing token, else shows it isn't paired", () => {
    expect(errorAction("denied", true)).toBe("failed");
    expect(errorAction("denied", false)).toBe("unpaired");
  });

  it("fails on every other code, and on a code-less error", () => {
    for (const code of ["pairing", "offline", "outdated", "bad", "limited"] as const) {
      expect(errorAction(code, true)).toBe("failed");
    }
    expect(errorAction(undefined, true)).toBe("failed");
  });
});
