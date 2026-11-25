import assert from "node:assert/strict";
import { mkdtempSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { classifyError, messageText, splitModel, toUsage, toWire } from "../src/translate.ts";

test("splitModel splits at the first slash", () => {
	assert.deepEqual(splitModel("anthropic/claude-sonnet-5-5"), { provider: "anthropic", id: "claude-sonnet-5-5" });
	assert.deepEqual(splitModel("openrouter/anthropic/claude"), { provider: "openrouter", id: "anthropic/claude" });
	assert.equal(splitModel("claude"), undefined);
	assert.equal(splitModel("/x"), undefined);
	assert.equal(splitModel("x/"), undefined);
});

test("toUsage keeps plain non-negative integers and a cost", () => {
	const u = toUsage({ input: 12.7, output: 3, cacheRead: 0, cacheWrite: 5, totalTokens: 20, cost: { total: 0.0123 } });
	assert.deepEqual(u, { input: 12, output: 3, cache_read: 0, cache_write: 5, cost_usd: 0.0123 });
	assert.equal(toUsage({ input: -1, output: 2 }), undefined);
	assert.equal(toUsage({ output: 2 }), undefined);
	assert.deepEqual(toUsage({ input: 1, output: 2, cost: { total: Number.NaN } }), { input: 1, output: 2 });
	assert.equal(toUsage({ input: 2 ** 60, output: 0 })!.input, Number.MAX_SAFE_INTEGER);
});

test("messageText joins text and thinking", () => {
	const m = { content: [{ type: "thinking", thinking: "hm" }, { type: "text", text: "a" }, { type: "toolCall" }, { type: "text", text: "b" }] };
	assert.deepEqual(messageText(m), { text: "ab", reasoning: "hm" });
});

test("classifyError", () => {
	assert.deepEqual(classifyError('401 {"type":"authentication_error"}'), { outcome: "auth_required" });
	assert.deepEqual(classifyError("No API key found for Anthropic."), { outcome: "auth_required" });
	assert.deepEqual(classifyError("429 rate_limit_error, retry-after: 30"), { outcome: "limited", retryAfterS: 30 });
	assert.deepEqual(classifyError("You have reached your usage limit"), { outcome: "limited" });
	assert.deepEqual(classifyError("socket hang up"), { outcome: "failed" });
});

test("toWire moves images to blobs and wraps look-alike references", () => {
	const dir = mkdtempSync(join(tmpdir(), "blob-"));
	const png = Buffer.from("not really a png");
	const w = toWire({ content: [{ type: "image", data: png.toString("base64"), mimeType: "image/png" }], x: undefined }, dir);
	const ref = w.content[0].data;
	assert.deepEqual(Object.keys(ref).sort(), ["blob_file", "media_type"]);
	assert.equal(ref.media_type, "image/png");
	assert.deepEqual(readFileSync(join(dir, ref.blob_file)), png);
	assert.equal("x" in w, false);
	assert.deepEqual(toWire({ blob_file: "a", media_type: "b" }, dir), { data: { blob_file: "a", media_type: "b" } });
	assert.deepEqual(toWire([1, undefined, "s"], dir), [1, null, "s"]);
});
