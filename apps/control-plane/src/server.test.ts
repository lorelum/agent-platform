import { describe, expect, test } from "bun:test";
import { handle } from "./server";

describe("GET /healthz", () => {
  test("returns 200 with status ok", async () => {
    const res = handle(new Request("http://localhost/healthz"));
    expect(res.status).toBe(200);
    await expect(res.json()).resolves.toEqual({ status: "ok" });
  });

  test("non-GET method returns 405 error envelope", async () => {
    const res = handle(new Request("http://localhost/healthz", { method: "POST" }));
    expect(res.status).toBe(405);
    const body = (await res.json()) as { code: string; message: string };
    expect(body.code).toBe("METHOD_NOT_ALLOWED");
    expect(body.message).toContain("GET");
  });
});

describe("unmatched routes", () => {
  test("returns 404 error envelope", async () => {
    const res = handle(new Request("http://localhost/nope"));
    expect(res.status).toBe(404);
    const body = (await res.json()) as { code: string; message: string };
    expect(body.code).toBe("NOT_FOUND");
    expect(body.message).toContain("/nope");
  });
});
