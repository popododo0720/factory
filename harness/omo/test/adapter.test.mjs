import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { createInterface } from "node:readline";
import { after, test } from "node:test";
import { fileURLToPath } from "node:url";
import { evaluateKeeperRead } from "../../lib/keeper.mjs";
import { PluginRegistry } from "../../lib/registry.mjs";
import { buildAgyArgs } from "../src/adapter_agy.mjs";
import { readOmoCredential } from "../src/keeper.mjs";
import { agyAuthPath, readAgyCredential } from "../src/keeper_agy.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const tempDirs = [];
function makeTmp() {
	const d = mkdtempSync(join(tmpdir(), "omo-adapter-test-"));
	tempDirs.push(d);
	return d;
}

after(() => {
	for (const d of tempDirs) rmSync(d, { recursive: true, force: true });
});

async function runTurn(adapterName, binEnv, input, model, credential) {
	const dir = makeTmp();
	for (const sub of ["sess", "blob", "work"]) mkdirSync(join(dir, sub));
	const env = {
		...process.env,
		...binEnv,
		FACTORY_SESSION_DIR: join(dir, "sess"),
		FACTORY_BLOB_DIR: join(dir, "blob"),
		FACTORY_WORKSPACE: join(dir, "work"),
	};
	if (credential) {
		const cf = join(dir, "cred.json");
		writeFileSync(cf, JSON.stringify(credential));
		env.FACTORY_CREDENTIAL_FILE = cf;
	}
	const child = spawn(join(here, "..", adapterName), [], { cwd: join(dir, "work"), env, stdio: ["pipe", "pipe", "pipe"] });
	const lines = [];
	const rl = createInterface({ input: child.stdout });
	const done = new Promise((ok, no) => {
		rl.on("line", (l) => {
			lines.push(JSON.parse(l));
			if (lines[lines.length - 1].type === "turn_end") ok();
		});
		rl.on("close", () => no(new Error("closed without turn_end")));
	});
	child.stdin.write(`${JSON.stringify({ type: "turn", turn_id: "tu_1", session_id: "se_1", input, model })}\n`);
	await done;
	child.stdin.end();
	const code = await new Promise((ok) => child.on("exit", ok));
	assert.equal(code, 0);
	return lines;
}

test("opencode and agy adapters map rate limits and auth errors", async () => {
	const ocBin = { OPENCODE_BIN: join(here, "fake-opencode.mjs") };
	const ocLimited = await runTurn("adapter", ocBin, "SCENARIO:429", "openai/gpt-5");
	assert.equal(ocLimited.find((e) => e.type === "turn_end").outcome, "limited");
	assert.equal(ocLimited.find((e) => e.type === "turn_end").retry_after_s, 9);

	const ocAuth = await runTurn("adapter", ocBin, "hi", "openai/gpt-5", { access_token: "reject-me" });
	assert.equal(ocAuth.find((e) => e.type === "turn_end").outcome, "auth_required");

	const agyBin = { AGY_BIN: join(here, "fake-agy.mjs") };
	const agyLimited = await runTurn("adapter-agy", agyBin, "SCENARIO:429", "gemini-3-pro");
	assert.equal(agyLimited.find((e) => e.type === "turn_end").outcome, "limited");
	assert.equal(agyLimited.find((e) => e.type === "turn_end").retry_after_s, 18);

	const agyAuth = await runTurn("adapter-agy", agyBin, "hi", "gemini-3-pro", { access_token: "reject-me" });
	assert.equal(agyAuth.find((e) => e.type === "turn_end").outcome, "auth_required");
});

test("readOmoCredential excludes refresh tokens", () => {
	const dir = makeTmp();
	writeFileSync(
		join(dir, "auth.json"),
		JSON.stringify({ access_token: "oc_tok", refresh_token: "oc_refresh", valid_until: new Date(Date.now() + 3600_000).toISOString() }),
	);
	const res = readOmoCredential({ FACTORY_LOGIN_DIR: dir });
	assert.equal(res.kind, "credential");
	assert.deepEqual(res.credential, { access_token: "oc_tok" });
});

test("buildAgyArgs places options before --print prompt (agy 1.6.1)", () => {
	assert.deepEqual(buildAgyArgs({ model: "gemini-3-pro", input: "ping" }), [
		"--output-format",
		"stream-json",
		"--dangerously-skip-permissions",
		"--no-server",
		"--model",
		"gemini-3-pro",
		"--print",
		"ping",
	]);
	assert.deepEqual(buildAgyArgs({ model: "gemini-3-pro", instructions: "be brief", input: "ping" }, "conv_123"), [
		"--output-format",
		"stream-json",
		"--dangerously-skip-permissions",
		"--no-server",
		"--model",
		"gemini-3-pro",
		"--conversation",
		"conv_123",
		"--print",
		"be brief\n\nping",
	]);
	const bad = spawnSync(
		join(here, "fake-agy.mjs"),
		["--print", "--output-format", "stream-json", "--dangerously-skip-permissions", "--no-server", "--model", "gemini-3-pro", "ping"],
		{ encoding: "utf8" },
	);
	assert.notEqual(bad.status, 0);
	assert.match(bad.stderr, /--print took "--output-format"/);
});

test("readOmoCredential supports persistent free mode marker and OMO_FREE_MODE env", () => {
	const dir = makeTmp();
	const now = Date.now();
	const missingFree = evaluateKeeperRead(readOmoCredential({ FACTORY_LOGIN_DIR: dir, OMO_FREE_MODE: "1" }), now);
	assert.equal(missingFree.type, "credential");
	assert.deepEqual(missingFree.credential, { mode: "free" });
	const missingDelta = Date.parse(missingFree.valid_until) - now;
	assert.ok(missingDelta >= 86_400_000 && missingDelta <= 90_000_000);

	writeFileSync(join(dir, "auth.json"), JSON.stringify({ mode: "free", refresh_token: "rt_drop" }));
	const first = readOmoCredential({ FACTORY_LOGIN_DIR: dir });
	const second = readOmoCredential({ FACTORY_LOGIN_DIR: dir });
	assert.equal(first.valid_until, second.valid_until);
	const markerFree = evaluateKeeperRead(first, now);
	assert.equal(markerFree.type, "credential");
	assert.deepEqual(markerFree.credential, { mode: "free" });
	assert.equal(JSON.stringify(markerFree).includes("rt_drop"), false);
	const markerDelta = Date.parse(markerFree.valid_until) - now;
	assert.ok(markerDelta >= 86_400_000 && markerDelta <= 90_000_000);
});

test("readAgyCredential uses dedicated agy path, supports api_key/access_token/oauth_token, and strips refresh tokens", async () => {
	const missingDir = makeTmp();
	assert.equal(agyAuthPath({ FACTORY_LOGIN_DIR: missingDir }), join(missingDir, "agy", "auth.json"));
	const missingRes = readAgyCredential({ FACTORY_LOGIN_DIR: missingDir });
	assert.equal(missingRes.kind, "needs_login");
	assert.match(missingRes.why, /\/agy\/auth\.json$/);
	assert.equal(missingRes.why.includes("opencode"), false);

	const dir = makeTmp();
	const customPath = join(dir, "custom-agy.json");
	writeFileSync(customPath, JSON.stringify({ api_key: "gk_test", refresh_token: "rt_drop" }));
	const apiRes = evaluateKeeperRead(readAgyCredential({ AGY_AUTH_PATH: customPath }));
	assert.equal(apiRes.type, "credential");
	assert.deepEqual(apiRes.credential, { api_key: "gk_test" });
	assert.equal(JSON.stringify(apiRes).includes("rt_drop"), false);

	const exp = Math.floor(Date.now() / 1000) + 3600;
	const hdr = Buffer.from(JSON.stringify({ alg: "none" })).toString("base64url");
	const pay = Buffer.from(JSON.stringify({ exp })).toString("base64url");
	const jwt = `${hdr}.${pay}.sig`;
	writeFileSync(join(dir, "auth.json"), JSON.stringify({ access_token: jwt, refreshToken: "rt_drop2" }));
	const accessRes = evaluateKeeperRead(readAgyCredential({ FACTORY_LOGIN_DIR: dir }));
	assert.equal(accessRes.type, "credential");
	assert.deepEqual(accessRes.credential, { access_token: jwt });
	assert.equal(accessRes.valid_until, new Date(exp * 1000).toISOString());
	assert.equal(JSON.stringify(accessRes).includes("rt_drop2"), false);

	const vu = new Date(Date.now() + 7200_000).toISOString();
	writeFileSync(join(dir, "auth.json"), JSON.stringify({ oauth_token: "ot_test", refresh_token: "rt_drop3", valid_until: vu }));
	const oauthRes = evaluateKeeperRead(readAgyCredential({ FACTORY_LOGIN_DIR: dir }));
	assert.equal(oauthRes.type, "credential");
	assert.deepEqual(oauthRes.credential, { oauth_token: "ot_test" });
	assert.equal(oauthRes.valid_until, vu);
	assert.equal(JSON.stringify(oauthRes).includes("rt_drop3"), false);

	const reg = new PluginRegistry({ rootDir: dirname(dirname(here)), env: {} });
	const manifest = reg.resolve("antigravity-cli-v1");
	assert.equal(manifest.keeperPath, join(here, "..", "src", "keeper_agy.mjs"));
	const loaded = await reg.loadKeeper("antigravity-cli-v1");
	assert.equal(loaded.readCredential({ FACTORY_LOGIN_DIR: missingDir }).why, missingRes.why);
});

test("buildAgyArgs and adapter-agy pass gemini settings only for api_key credentials without OAuth", async () => {
	assert.deepEqual(buildAgyArgs({ model: "gemini-3-pro", input: "ping" }, undefined, { api_key: "gk_test" }), [
		"--output-format",
		"stream-json",
		"--dangerously-skip-permissions",
		"--no-server",
		"--model",
		"gemini-3-pro",
		"--settings",
		'{"modelProvider":"gemini"}',
		"--print",
		"ping",
	]);
	assert.deepEqual(buildAgyArgs({ model: "gemini-3-pro", input: "ping" }, undefined, { access_token: "at_test", api_key: "gk_test" }), [
		"--output-format",
		"stream-json",
		"--dangerously-skip-permissions",
		"--no-server",
		"--model",
		"gemini-3-pro",
		"--print",
		"ping",
	]);
	assert.deepEqual(buildAgyArgs({ model: "gemini-3-pro", input: "ping" }, undefined, { oauth_token: "ot_test", api_key: "gk_test" }), [
		"--output-format",
		"stream-json",
		"--dangerously-skip-permissions",
		"--no-server",
		"--model",
		"gemini-3-pro",
		"--print",
		"ping",
	]);

	const agyBin = { AGY_BIN: join(here, "fake-agy.mjs") };
	const apiTurn = await runTurn("adapter-agy", agyBin, "SCENARIO:CHECK_GEMINI_API_KEY", "gemini-3-pro", { api_key: "gk_test" });
	assert.equal(apiTurn.find((e) => e.type === "turn_end").outcome, "completed");
	assert.equal(apiTurn.find((e) => e.type === "turn_end").final_text, "GEMINI_API_KEY_OK");

	const oauthTurn = await runTurn("adapter-agy", agyBin, "SCENARIO:CHECK_OAUTH", "gemini-3-pro", {
		access_token: "at_test",
		api_key: "gk_test",
	});
	assert.equal(oauthTurn.find((e) => e.type === "turn_end").outcome, "completed");
	assert.equal(oauthTurn.find((e) => e.type === "turn_end").final_text, "OAUTH_OK");
});
