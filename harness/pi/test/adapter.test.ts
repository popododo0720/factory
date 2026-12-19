// The real adapter and real pi against test/fake-llm.mjs, for cases adapter-test does not script.
import assert from "node:assert/strict";
import { type ChildProcess, spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { createInterface } from "node:readline";
import { after, before, test } from "node:test";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const tmp = mkdtempSync(join(tmpdir(), "pi-adapter-test-"));
const credFile = join(tmp, "credential.json");
let llm: ChildProcess;
let port = "";

before(async () => {
	llm = spawn(process.execPath, [join(here, "fake-llm.mjs")], {
		env: { ...process.env, FAKE_CRED_FILE: credFile },
		stdio: ["ignore", "pipe", "ignore"],
	});
	port = await new Promise((ok) => llm.stdout!.once("data", (d) => ok(String(d).trim())));
});
after(async () => {
	// Wait for fake-llm to exit before removing the directory it was given.
	if (llm.exitCode === null && llm.signalCode === null) {
		const closed = new Promise((ok) => llm.once("close", ok));
		llm.kill();
		await closed;
	}
	rmSync(tmp, { recursive: true, force: true });
});

// Run one turn in a fresh adapter; return every stdout line as raw text.
type Opts = { instructions?: string; credential?: string; model?: string; settings?: object; turnId?: string; sessionId?: string };
async function turn(input: string, opts: Opts = {}): Promise<string[]> {
	const dir = mkdtempSync(join(tmp, "run-"));
	for (const d of ["agent", "session", "blob", "work"]) mkdirSync(join(dir, d));
	const provider: Record<string, unknown> = { baseUrl: `http://127.0.0.1:${port}/v1`, api: "openai-completions", models: [{ id: "fake-a" }] };
	if (opts.credential === undefined) provider.apiKey = "fake";
	writeFileSync(join(dir, "agent", "models.json"), JSON.stringify({ providers: { fake: provider } }));
	if (opts.settings) writeFileSync(join(dir, "agent", "settings.json"), JSON.stringify(opts.settings));
	const env: Record<string, string | undefined> = {
		...process.env,
		PI_CODING_AGENT_DIR: join(dir, "agent"),
		FACTORY_SESSION_DIR: join(dir, "session"),
		FACTORY_BLOB_DIR: join(dir, "blob"),
		FACTORY_WORKSPACE: join(dir, "work"),
	};
	if (opts.credential !== undefined) {
		writeFileSync(credFile, JSON.stringify({ access_token: opts.credential }));
		env.FACTORY_CREDENTIAL_FILE = credFile;
	}
	const child = spawn(join(here, "..", "adapter"), [], { cwd: join(dir, "work"), env, stdio: ["pipe", "pipe", "ignore"] });
	const lines: string[] = [];
	const rl = createInterface({ input: child.stdout! });
	const ended = new Promise<void>((ok, no) => {
		rl.on("line", (l) => {
			lines.push(l);
			if (JSON.parse(l).type === "turn_end") ok();
		});
		rl.on("close", () => no(new Error("no turn_end before the adapter stopped")));
	});
	const cmd = { type: "turn", turn_id: opts.turnId ?? "t1", session_id: opts.sessionId ?? "s1", input, model: opts.model ?? "fake/fake-a", instructions: opts.instructions };
	child.stdin!.write(`${JSON.stringify(cmd)}\n`);
	const late = setTimeout(() => child.kill(), 60_000);
	await ended.finally(() => clearTimeout(late));
	child.stdin!.end();
	const code = await new Promise((ok) => child.on("exit", ok));
	assert.equal(code, 0);
	return lines;
}

const events = (lines: string[]) => lines.map((l) => JSON.parse(l));
const turnEnd = (lines: string[]) => events(lines).find((e) => e.type === "turn_end");

test("a line over 16 MiB is never written; the turn fails and closes its step", async () => {
	const lines = await turn("SCENARIO:plain", { instructions: "가".repeat(6 * 1024 * 1024) }); // 18 MiB in UTF-8
	for (const l of lines) assert.ok(Buffer.byteLength(l) + 1 <= 16 * 1024 * 1024, "line too long");
	const end = turnEnd(lines);
	assert.equal(end.outcome, "failed");
	assert.match(end.error, /16 MiB/);
	assert.equal(events(lines).filter((e) => e.type === "step_start").length, 0);
});

test("an HTTP 400 that mentions 403 is failed, not auth_required", async () => {
	const end = turnEnd(await turn("SCENARIO:status400"));
	assert.equal(end.outcome, "failed");
	assert.match(end.error, /^400:? /);
});

test("a token rotated during a request is retried with the new token", async () => {
	const lines = await turn("SCENARIO:rotate", { credential: "first" });
	const end = turnEnd(lines);
	assert.equal(end.outcome, "completed", JSON.stringify(end));
	assert.equal(end.final_text, "scenario rotate ok");
	assert.ok(events(lines).some((e) => e.type === "note" && e.kind === "retry"));
});

test("a rejected token that was not rotated is auth_required", async () => {
	const end = turnEnd(await turn("SCENARIO:reject401", { credential: "first" }));
	assert.equal(end.outcome, "auth_required", JSON.stringify(end));
});

// The longest ids the runner may send (SPEC §3).
const id128 = (c: string) => c + "-".repeat(126) + c;

test("a turn_end that would not fit still ends the turn, failed and cut down, with the full turn_id", async () => {
	const turnId = id128("t");
	const lines = await turn("hi", { model: `fake/${"x".repeat(16 * 1024 * 1024)}`, turnId, sessionId: id128("s") });
	for (const l of lines) assert.ok(Buffer.byteLength(l) + 1 <= 16 * 1024 * 1024, "line too long");
	const end = turnEnd(lines);
	assert.equal(end.outcome, "failed");
	assert.equal(end.turn_id, turnId);
	assert.match(end.error, /^\[cut: line over 16 MiB\] unknown model /);
	assert.ok(end.error.length <= 4096 + 30, `error not cut: ${end.error.length}`);
});

test("128-character turn_id and session_id run a turn", async () => {
	const lines = await turn("SCENARIO:plain", { turnId: id128("t"), sessionId: id128("s") });
	const end = turnEnd(lines);
	assert.equal(end.outcome, "completed", JSON.stringify(end));
	for (const e of events(lines).filter((e) => "turn_id" in e)) assert.equal(e.turn_id, id128("t"));
});

test("a token rotated during a request that pi does not retry is failed, not auth_required", async () => {
	const end = turnEnd(await turn("SCENARIO:rotate", { credential: "first", settings: { retry: { enabled: false } } }));
	assert.equal(end.outcome, "failed", JSON.stringify(end));
	assert.match(end.error, /credential rotated/);
});

test("api_key credential file and default session agent dir work without PI_CODING_AGENT_DIR", async () => {
	const dir = mkdtempSync(join(tmp, "apikey-"));
	for (const d of ["session", "blob", "work"]) mkdirSync(join(dir, d));
	const agentDir = join(dir, "session", "pi-agent");
	mkdirSync(agentDir, { recursive: true });
	writeFileSync(
		join(agentDir, "models.json"),
		JSON.stringify({ providers: { fake: { baseUrl: `http://127.0.0.1:${port}/v1`, api: "openai-completions", models: [{ id: "fake-a" }] } } }),
	);
	const apiCred = join(dir, "cred.json");
	writeFileSync(apiCred, JSON.stringify({ api_key: "sk-fake-key" }));
	const env: Record<string, string | undefined> = {
		...process.env,
		FACTORY_SESSION_DIR: join(dir, "session"),
		FACTORY_BLOB_DIR: join(dir, "blob"),
		FACTORY_WORKSPACE: join(dir, "work"),
		FACTORY_CREDENTIAL_FILE: apiCred,
	};
	delete env.PI_CODING_AGENT_DIR;
	const child = spawn(join(here, "..", "adapter"), [], { cwd: join(dir, "work"), env, stdio: ["pipe", "pipe", "ignore"] });
	const lines: string[] = [];
	const rl = createInterface({ input: child.stdout! });
	const ended = new Promise<void>((ok, no) => {
		rl.on("line", (l) => {
			lines.push(l);
			if (JSON.parse(l).type === "turn_end") ok();
		});
		rl.on("close", () => no(new Error("no turn_end before the adapter stopped")));
	});
	child.stdin!.write(`${JSON.stringify({ type: "turn", turn_id: "t1", session_id: "s1", input: "SCENARIO:plain", model: "fake/fake-a" })}\n`);
	const late = setTimeout(() => child.kill(), 60_000);
	await ended.finally(() => clearTimeout(late));
	child.stdin!.end();
	const code = await new Promise((ok) => child.on("exit", ok));
	assert.equal(code, 0);
	assert.equal(turnEnd(lines).outcome, "completed", JSON.stringify(turnEnd(lines)));
});
