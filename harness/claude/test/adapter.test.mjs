import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { createInterface } from "node:readline";
import { after, test } from "node:test";
import { fileURLToPath } from "node:url";
import { readClaudeCredential } from "../src/keeper.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const fakeBin = join(here, "fake-claude.mjs");
const adapterBin = join(here, "..", "adapter");
const tempDirs = [];
function makeTmp() {
	const d = mkdtempSync(join(tmpdir(), "claude-adapter-test-"));
	tempDirs.push(d);
	return d;
}

after(() => {
	for (const d of tempDirs) rmSync(d, { recursive: true, force: true });
});

async function runOneTurn(input, { credential } = {}) {
	const dir = makeTmp();
	for (const sub of ["sess", "blob", "work"]) mkdirSync(join(dir, sub));
	const env = {
		...process.env,
		CLAUDE_BIN: fakeBin,
		FACTORY_SESSION_DIR: join(dir, "sess"),
		FACTORY_BLOB_DIR: join(dir, "blob"),
		FACTORY_WORKSPACE: join(dir, "work"),
	};
	if (credential) {
		const cf = join(dir, "cred.json");
		writeFileSync(cf, JSON.stringify(credential));
		env.FACTORY_CREDENTIAL_FILE = cf;
	}
	const child = spawn(adapterBin, [], { cwd: join(dir, "work"), env, stdio: ["pipe", "pipe", "pipe"] });
	const lines = [];
	const rl = createInterface({ input: child.stdout });
	const done = new Promise((ok, no) => {
		rl.on("line", (l) => {
			lines.push(JSON.parse(l));
			if (lines[lines.length - 1].type === "turn_end") ok();
		});
		rl.on("close", () => no(new Error("closed without turn_end")));
	});
	child.stdin.write(`${JSON.stringify({ type: "turn", turn_id: "tu_1", session_id: "se_1", input, model: "claude-sonnet-4-5" })}\n`);
	await done;
	child.stdin.end();
	const code = await new Promise((ok) => child.on("exit", ok));
	assert.equal(code, 0);
	return lines;
}

test("claude adapter reports rate limits and auth errors", async () => {
	const limited = await runOneTurn("SCENARIO:429");
	const endL = limited.find((e) => e.type === "turn_end");
	assert.equal(endL.outcome, "limited");
	assert.equal(endL.retry_after_s, 15);

	const auth = await runOneTurn("hi", { credential: { access_token: "reject-me" } });
	assert.equal(auth.find((e) => e.type === "turn_end").outcome, "auth_required");
});

test("readClaudeCredential strips refresh tokens and validates expiry", () => {
	const dir = makeTmp();
	const credPath = join(dir, ".credentials.json");
	writeFileSync(
		credPath,
		JSON.stringify({
			claudeAiOauth: {
				accessToken: "sk-ant-oat-1",
				refreshToken: "sk-ant-ort-secret",
				expiresAt: Date.now() + 3600_000,
			},
		}),
	);
	const res = readClaudeCredential({ FACTORY_LOGIN_DIR: dir });
	assert.equal(res.kind, "credential");
	assert.deepEqual(res.credential, { access_token: "sk-ant-oat-1" });
});
