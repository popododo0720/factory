import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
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

test("classifyError trusts the leading status and the provider error type only", () => {
	const auth = '401 {"type":"error","error":{"type":"authentication_error","message":"OAuth access token is invalid."}}';
	assert.equal(classifyError(auth).outcome, "auth_required");
	assert.equal(classifyError("No API key found for Anthropic.\n\nUse /login").outcome, "auth_required");
	assert.equal(classifyError('403 {"error":{"type":"authentication_error"}}').outcome, "auth_required");
	assert.equal(classifyError('403 {"error":{"type":"permission_error","message":"model not allowed"}}').outcome, "failed");
	assert.equal(classifyError('429 {"error":{"type":"rate_limit_error"}}').outcome, "limited");
	assert.equal(classifyError('400 {"error":{"code":"insufficient_quota"}}').outcome, "limited");
	assert.equal(classifyError('400 {"error":{"message":"request 403 failed, retry 429 times"}}').outcome, "failed");
	assert.equal(classifyError('401: {"type":"authentication_error"}').outcome, "auth_required");
	assert.equal(classifyError('400: {"type":"invalid_request_error","message":"request 403 has a bad field"}').outcome, "failed");
	assert.equal(classifyError('openai API error (401): {"error":{"message":"bad key"}}').outcome, "auth_required");
	assert.equal(classifyError("github-copilot API error (429): slow down").outcome, "limited");
	assert.equal(classifyError('{"type":"error","error":{"type":"rate_limit_error","message":"x"}}').outcome, "limited");
	assert.equal(classifyError('{"type":"error","error":{"type":"overloaded_error","message":"x"}}').outcome, "failed");
	assert.equal(classifyError("4011 things").outcome, "failed");
	assert.equal(classifyError("rate_limit_exceeded: Rate limited").outcome, "limited");
	assert.equal(classifyError("invalid_api_key: Incorrect API key provided").outcome, "auth_required");
	assert.equal(classifyError("server_error: something broke").outcome, "failed");
	assert.equal(classifyError("authentication_method_not_supported: nope").outcome, "failed");
	assert.equal(classifyError("quota_config_invalid: nope").outcome, "failed");
	assert.equal(classifyError('{"type":"error","error":{"type":"authentication_error_x"}}').outcome, "failed");
	assert.equal(classifyError("Error: rate limited").outcome, "failed");
	assert.equal(classifyError("socket hang up after 401 bytes").outcome, "failed");
	assert.equal(classifyError("You have reached your usage limit").outcome, "failed");
});

test("toWire moves images to blobs and wraps look-alike references", (t) => {
	const dir = mkdtempSync(join(tmpdir(), "blob-"));
	t.after(() => rmSync(dir, { recursive: true, force: true }));
	const png = Buffer.from("not really a png");
	const w = toWire({ content: [{ type: "image", data: png.toString("base64"), mimeType: "image/png" }], x: undefined }, dir);
	const ref = w.content[0].data;
	assert.deepEqual(Object.keys(ref).sort(), ["blob_file", "media_type"]);
	assert.equal(ref.media_type, "image/png");
	assert.deepEqual(readFileSync(join(dir, ref.blob_file)), png);
	assert.equal("x" in w, false);
	assert.deepEqual(toWire({ blob_file: "a", media_type: "b" }, dir), { entries: [["blob_file", "a"], ["media_type", "b"]] });
	assert.deepEqual(toWire({ x: [{ media_type: 1, blob_file: { blob_file: "a", media_type: "b" } }] }, dir), {
		x: [{ entries: [["media_type", 1], ["blob_file", { entries: [["blob_file", "a"], ["media_type", "b"]] }]] }],
	});
	assert.deepEqual(toWire([1, undefined, "s"], dir), [1, null, "s"]);
	assert.deepEqual(toWire({ blob_file: "a", media_type: "b", size: undefined, f: () => 1 }, dir), {
		entries: [["blob_file", "a"], ["media_type", "b"]],
	});
});
