import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { createInterface } from "node:readline";
import { after, test } from "node:test";
import { fileURLToPath } from "node:url";
import { buildAgyArgs } from "../src/adapter_agy.mjs";
import { readOmoCredential } from "../src/keeper.mjs";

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
