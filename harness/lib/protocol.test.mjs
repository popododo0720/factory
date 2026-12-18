import assert from "node:assert/strict";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { PassThrough } from "node:stream";
import { after, test } from "node:test";
import { evaluateKeeperRead, runKeeper, stripRefreshKeys } from "./keeper.mjs";
import {
	classifyFailure,
	killGroup,
	normalizeUsage,
	readCredentialFile,
	sanitizeWire,
	SessionStore,
	spawnGroup,
	TurnEmitter,
	writeBlob,
} from "./protocol.mjs";

const tempDirs = [];
function makeTmp() {
	const d = mkdtempSync(join(tmpdir(), "harness-lib-test-"));
	tempDirs.push(d);
	return d;
}

after(() => {
	for (const d of tempDirs) rmSync(d, { recursive: true, force: true });
});

test("sanitizeWire wraps look-alike blob refs and offloads images", () => {
	const dir = makeTmp();
	const forged = sanitizeWire({ blob_file: "evil.txt", media_type: "text/plain" }, dir);
	assert.deepEqual(forged, { entries: [["blob_file", "evil.txt"], ["media_type", "text/plain"]] });

	const img = sanitizeWire({ type: "image", data: Buffer.from("png").toString("base64"), mimeType: "image/png" }, dir);
	assert.equal(img.type, "image");
	assert.equal(img.data.media_type, "image/png");
	assert.ok(existsSync(join(dir, img.data.blob_file)));
});

test("writeBlob stores file atomically with expected contents", () => {
	const dir = makeTmp();
	const ref = writeBlob(dir, Buffer.from("hello"), "text/plain");
	assert.equal(ref.media_type, "text/plain");
	assert.equal(readFileSync(join(dir, ref.blob_file), "utf8"), "hello");
});

test("TurnEmitter enforces order, auto-step, tool closing, and failed error", () => {
	const out = [];
	const em = new TurnEmitter("tu_1", (ev) => {
		out.push(ev);
		return true;
	});
	em.context({ model: "m1", system_prompt: "be terse" });
	em.delta("text", "hi");
	const c1 = em.toolStart("bash", { cmd: "echo 1" });
	em.toolEnd(c1, { stdout: "1" }, false);
	em.toolStart("read", { path: "a" });
	em.endTurn("failed", { error: "" });
	em.endTurn("completed");

	assert.deepEqual(
		out.map((e) => e.type),
		["context", "step_start", "delta", "tool_start", "tool_end", "tool_start", "tool_end", "step_end", "turn_end"],
	);
	assert.equal(out[out.length - 1].outcome, "failed");
	assert.ok(out[out.length - 1].error.length > 0);
	assert.equal(out[6].is_error, true);
});

test("SessionStore isolates distinct sessions and persists on disk", () => {
	const dir = makeTmp();
	const store1 = new SessionStore(dir, "claude");
	store1.set("sess-a", "back-1");
	store1.set("sess-b", "back-2");
	const store2 = new SessionStore(dir, "claude");
	assert.equal(store2.get("sess-a"), "back-1");
	assert.equal(store2.get("sess-b"), "back-2");
	assert.equal(store2.get("sess-c"), undefined);
});

test("readCredentialFile re-reads rotated token", () => {
	const dir = makeTmp();
	const f = join(dir, "cred.json");
	writeFileSync(f, JSON.stringify({ access_token: "t1" }));
	assert.equal(readCredentialFile({ FACTORY_CREDENTIAL_FILE: f }).access_token, "t1");
	writeFileSync(f, JSON.stringify({ access_token: "t2" }));
	assert.equal(readCredentialFile({ FACTORY_CREDENTIAL_FILE: f }).access_token, "t2");
});

test("classifyFailure recognizes limited, auth_required, and failed", () => {
	assert.deepEqual(classifyFailure("HTTP 429 rate_limit_exceeded; retry-after: 12s"), {
		outcome: "limited",
		error: "HTTP 429 rate_limit_exceeded; retry-after: 12s",
		retry_after_s: 12,
	});
	assert.deepEqual(classifyFailure("401 authentication_error: token expired"), {
		outcome: "auth_required",
		error: "401 authentication_error: token expired",
	});
	assert.equal(classifyFailure("unexpected exit", 2).outcome, "failed");
});

test("normalizeUsage clamps counts and omits missing optionals", () => {
	assert.deepEqual(
		normalizeUsage({ input_tokens: 10, output_tokens: 5, cache_read_input_tokens: 3, total_cost_usd: 0.01 }),
		{ input: 10, output: 5, cache_read: 3, cost_usd: 0.01 },
	);
	assert.equal(normalizeUsage({}), undefined);
});

test("killGroup terminates child process group cleanly", async () => {
	const child = spawnGroup("sh", ["-c", "sleep 30 & wait"], { stdin: "ignore", stderr: "ignore" });
	await new Promise((r) => setTimeout(r, 50));
	await killGroup(child, 500);
	assert.ok(child.exitCode !== null || child.signalCode !== null);
});

test("stripRefreshKeys and evaluateKeeperRead never emit refresh tokens", () => {
	assert.deepEqual(
		stripRefreshKeys({ access_token: "ok", refresh_token: "secret", nested: { refreshToken: "s2" } }),
		{ access_token: "ok", nested: {} },
	);
	const future = new Date(Date.now() + 3600_000).toISOString();
	const rec = evaluateKeeperRead({
		kind: "credential",
		credential: { access_token: "a1", refresh_token: "rt" },
		valid_until: future,
	});
	assert.equal(rec.type, "credential");
	assert.deepEqual(rec.credential, { access_token: "a1" });

	const expired = evaluateKeeperRead({
		kind: "credential",
		credential: { access_token: "a1" },
		valid_until: new Date(Date.now() - 1000).toISOString(),
	});
	assert.equal(expired.type, "needs_login");
});

test("runKeeper deduplicates identical emissions and closes on stdin EOF", async () => {
	const stdout = new PassThrough();
	const stdin = new PassThrough();
	const lines = [];
	stdout.on("data", (d) => {
		for (const l of String(d).split("\n")) if (l) lines.push(JSON.parse(l));
	});
	let count = 0;
	const fixedExpiry = new Date(Date.now() + 3600_000).toISOString();
	const p = runKeeper({
		pollMs: 20,
		stdin,
		stdout,
		readCred: async () => {
			count += 1;
			return count < 3
				? { kind: "needs_login", why: "waiting" }
				: { kind: "credential", credential: { access_token: "tok" }, valid_until: fixedExpiry };
		},
	});
	await new Promise((r) => setTimeout(r, 90));
	stdin.end();
	await p;
	assert.equal(lines.length, 2);
	assert.equal(lines[0].type, "needs_login");
	assert.equal(lines[1].type, "credential");
});
