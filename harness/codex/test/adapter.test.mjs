import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { createInterface } from "node:readline";
import { after, test } from "node:test";
import { fileURLToPath } from "node:url";
import { evaluateKeeperRead } from "../../lib/keeper.mjs";
import { readCodexCredential } from "../src/keeper.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const fakeBin = join(here, "fake-codex.mjs");
const adapterBin = join(here, "..", "adapter");
const tempDirs = [];
function makeTmp() {
	const d = mkdtempSync(join(tmpdir(), "codex-adapter-test-"));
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
		CODEX_BIN: fakeBin,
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
	child.stdin.write(`${JSON.stringify({ type: "turn", turn_id: "tu_1", session_id: "se_1", input, model: "gpt-5.3-codex" })}\n`);
	await done;
	child.stdin.end();
	const code = await new Promise((ok) => child.on("exit", ok));
	assert.equal(code, 0);
	return { lines, sessDir: join(dir, "sess") };
}

test("codex adapter cleans ephemeral auth.json and classifies limits/auth", async () => {
	const okRun = await runOneTurn("Remember this code word: cedar91. Reply with OK.", {
		credential: { access_token: "good-tok" },
	});
	assert.equal(okRun.lines.find((e) => e.type === "turn_end").outcome, "completed");
	assert.equal(existsSync(join(okRun.sessDir, "codex-home", "auth.json")), false);

	const limited = await runOneTurn("SCENARIO:429");
	const endL = limited.lines.find((e) => e.type === "turn_end");
	assert.equal(endL.outcome, "limited");
	assert.equal(endL.retry_after_s, 22);

	const auth = await runOneTurn("hi", { credential: { access_token: "reject-me" } });
	assert.equal(auth.lines.find((e) => e.type === "turn_end").outcome, "auth_required");
});

test("readCodexCredential extracts JWT expiry and strips refresh_token", () => {
	const dir = makeTmp();
	const exp = Math.floor(Date.now() / 1000) + 3600;
	const hdr = Buffer.from(JSON.stringify({ alg: "none" })).toString("base64url");
	const pay = Buffer.from(JSON.stringify({ exp })).toString("base64url");
	const jwt = `${hdr}.${pay}.sig`;
	writeFileSync(
		join(dir, "auth.json"),
		JSON.stringify({ tokens: { access_token: jwt, refresh_token: "rt_secret" } }),
	);
	const res = readCodexCredential({ FACTORY_LOGIN_DIR: dir });
	assert.equal(res.kind, "credential");
	assert.deepEqual(res.credential, { access_token: jwt });
	assert.equal(res.valid_until, new Date(exp * 1000).toISOString());
});

test("codex keeper forwards non-refresh ChatGPT OAuth fields and adapter writes ephemeral auth.json", async () => {
	const dir = makeTmp();
	const exp = Math.floor(Date.now() / 1000) + 3600;
	const hdr = Buffer.from(JSON.stringify({ alg: "none" })).toString("base64url");
	const pay = Buffer.from(JSON.stringify({ exp })).toString("base64url");
	const accessJwt = `${hdr}.${pay}.access`;
	const idJwt = `${hdr}.${pay}.id`;
	const oauthProv = { issuer: "https://auth.openai.com", client_id: "app_test" };
	writeFileSync(
		join(dir, "auth.json"),
		JSON.stringify({
			auth_mode: "chatgpt",
			OPENAI_API_KEY: null,
			tokens: {
				id_token: idJwt,
				access_token: accessJwt,
				refresh_token: "rt_secret",
				account_id: "acct_123",
				login_owner_id: "owner_456",
				oauth_provenance: oauthProv,
			},
			last_refresh: "2026-12-19T19:10:00Z",
		}),
	);
	const rawRes = readCodexCredential({ FACTORY_LOGIN_DIR: dir });
	const evaluated = evaluateKeeperRead(rawRes);
	assert.equal(evaluated.type, "credential");
	assert.equal(evaluated.valid_until, new Date(exp * 1000).toISOString());
	assert.deepEqual(evaluated.credential, {
		access_token: accessJwt,
		id_token: idJwt,
		account_id: "acct_123",
		login_owner_id: "owner_456",
		oauth_provenance: oauthProv,
		auth_mode: "chatgpt",
		last_refresh: "2026-12-19T19:10:00Z",
	});
	assert.equal("refresh_token" in evaluated.credential, false);
	assert.equal(JSON.stringify(evaluated).includes("rt_secret"), false);

	const run = await runOneTurn("SCENARIO:CHECK_CHATGPT_AUTH", { credential: evaluated.credential });
	const end = run.lines.find((e) => e.type === "turn_end");
	assert.equal(end.outcome, "completed");
	assert.equal(end.final_text, "AUTH_OK");
	assert.equal(existsSync(join(run.sessDir, "codex-home", "auth.json")), false);
});
