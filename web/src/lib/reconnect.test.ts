import { describe, expect, it } from "vitest";
import {
  nextReconnectDelay,
  RECONNECT_JITTER_MS,
  RECONNECT_MAX_MS,
  RECONNECT_MIN_MS,
} from "./reconnect";

describe("nextReconnectDelay", () => {
  it("grows instead of staying flat", () => {
    const noJitter = () => 0;
    expect(nextReconnectDelay(RECONNECT_MIN_MS, noJitter)).toBe(RECONNECT_MIN_MS * 2);
    expect(nextReconnectDelay(RECONNECT_MIN_MS * 2, noJitter)).toBe(RECONNECT_MIN_MS * 4);
  });

  it("stops at the cap", () => {
    const noJitter = () => 0;
    let d = RECONNECT_MIN_MS;
    for (let i = 0; i < 20; i++) d = nextReconnectDelay(d, noJitter);
    expect(d).toBe(RECONNECT_MAX_MS);
  });

  it("adds jitter so tabs do not all return at once", () => {
    const d = nextReconnectDelay(RECONNECT_MIN_MS, () => 0.999);
    expect(d).toBeGreaterThan(RECONNECT_MIN_MS * 2);
    expect(d).toBeLessThanOrEqual(RECONNECT_MIN_MS * 2 + RECONNECT_JITTER_MS);
  });

  it("never returns less than one step, whatever it is handed", () => {
    expect(nextReconnectDelay(0, () => 0)).toBe(RECONNECT_MIN_MS * 2);
    expect(nextReconnectDelay(-5000, () => 0)).toBe(RECONNECT_MIN_MS * 2);
  });
});
