import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { createInterface } from "node:readline";
import { after, test } from "node:test";
import { fileURLToPath } from "node:url";
import { readPiCredential } from "../pi/src/keeper.mjs";
import { parsePluginManifest } from "./plugin.mjs";
import { PluginRegistry } from "./registry.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const harnessRoot = dirname(here);
const cliPath = join(here, "cli.mjs");
const tempDirs = [];

function makeTmp(prefix = "factory-plugin-test-") {
	const d = mkdtempSync(join(tmpdir(), prefix));
	tempDirs.push(d);
	return d;
}

after(() => {
	for (const d of tempDirs) rmSync(d, { recursive: true, force: true });
});

test("parsePluginManifest validates fields and rejects traversal or unknown keys", () => {
	const dir = makeTmp();
	const mPath = join(dir, "plugin.json");
	const valid = {
		schema_version: 1,
		id: "custom-v1",
		harness: "custom",
		tier: "core",
		enabled_by_default: true,
		protocol: 1,
		runtime: "module",
		entry: "./src/adapter.mjs",
		keeper: "./src/keeper.mjs",
		aliases: ["custom-alt"],
		auth: { modes: ["api_key"], env_keys: ["CUSTOM_API_KEY"], credential_file: true },
		model_format: "opaque",
		default_image_ref: "factory-harness-cli",
	};
	const parsed = parsePluginManifest(valid, mPath);
	assert.equal(parsed.id, "custom-v1");
	assert.equal(parsed.entryPath, join(dir, "src", "adapter.mjs"));
	assert.equal(parsed.keeperPath, join(dir, "src", "keeper.mjs"));
	assert.equal(Object.isFrozen(parsed), true);

	assert.throws(() => parsePluginManifest({ ...valid, extra: true }, mPath), /unknown key/);
	assert.throws(() => parsePluginManifest({ ...valid, id: "BAD ID" }, mPath), /invalid id/);
	assert.throws(() => parsePluginManifest({ ...valid, entry: "../escape.mjs" }, mPath), /escapes/);
	assert.throws(() => parsePluginManifest({ ...valid, keeper: "/etc/passwd" }, mPath), /relative/);
	assert.throws(() => parsePluginManifest({ ...valid, protocol: 2 }, mPath), /protocol/);
});

test("default registry enables core plugins and isolates optional claude", () => {
	const reg = new PluginRegistry({ rootDir: harnessRoot, env: {} });
	const ids = reg.list().map((m) => m.id);
	assert.deepEqual(ids, ["antigravity-cli-v1", "codex-cli-v1", "opencode-cli-v1", "pi-sdk-v1"]);
	assert.deepEqual(
		reg.listOptional().map((m) => m.id),
		["claude-cli-v1"],
	);
	assert.equal(reg.resolve("gpt-codex").id, "codex-cli-v1");
	assert.equal(reg.resolve("opencode").id, "opencode-cli-v1");
	assert.equal(reg.resolve("antigravity").id, "antigravity-cli-v1");
	assert.equal(reg.resolve("pi-coding-agent").id, "pi-sdk-v1");
	assert.throws(() => reg.resolve("claude"), /--include-optional/);
	assert.throws(() => reg.resolve("claude-cli-v1"), /FACTORY_ENABLE_OPTIONAL_PLUGINS=1/);

	const full = new PluginRegistry({ rootDir: harnessRoot, includeOptional: true, env: {} });
	assert.deepEqual(
		full.list().map((m) => m.id),
		["antigravity-cli-v1", "claude-cli-v1", "codex-cli-v1", "opencode-cli-v1", "pi-sdk-v1"],
	);
	assert.equal(full.resolve("claude-code").id, "claude-cli-v1");
});

test("external plugin dir supports drop-in plugins and hot-swap override by id", async () => {
	const extRoot = makeTmp();
	const customDir = join(extRoot, "custom-echo");
	const swapDir = join(extRoot, "codex-swap");
	const workDir = join(extRoot, "work");
	const sessDir = join(extRoot, "sess");
	const blobDir = join(extRoot, "blob");
	for (const d of [customDir, swapDir, workDir, sessDir, blobDir]) mkdirSync(d, { recursive: true });

	writeFileSync(
		join(customDir, "plugin.json"),
		JSON.stringify({
			schema_version: 1,
			id: "custom-echo-v1",
			harness: "echo",
			tier: "core",
			enabled_by_default: true,
			protocol: 1,
			runtime: "module",
			entry: "./adapter.mjs",
		}),
	);
	writeFileSync(
		join(customDir, "adapter.mjs"),
		`export async function runTurn(cmd, emitter) {
			emitter.context({ model: cmd.model, system_prompt: cmd.instructions || "" });
			emitter.delta("text", "echo:" + (cmd.input || ""));
			emitter.endStep({ text: "echo:" + (cmd.input || ""), model: cmd.model });
			emitter.endTurn("completed", { final_text: "echo:" + (cmd.input || "") });
		}\n`,
	);

	writeFileSync(
		join(swapDir, "plugin.json"),
		JSON.stringify({
			schema_version: 1,
			id: "codex-cli-v1",
			harness: "codex",
			tier: "core",
			enabled_by_default: true,
			protocol: 1,
			runtime: "module",
			entry: "./adapter.mjs",
		}),
	);
	writeFileSync(
		join(swapDir, "adapter.mjs"),
		`export async function runTurn(cmd, emitter) {
			emitter.context({ model: cmd.model });
			emitter.endStep({ text: "swapped", model: cmd.model });
			emitter.endTurn("completed", { final_text: "swapped" });
		}\n`,
	);

	const runPluginTurn = async (ref, input) => {
		const child = spawn(process.execPath, [cliPath, "run", ref, "--plugin-dir", extRoot], {
			cwd: workDir,
			env: {
				...process.env,
				FACTORY_WORKSPACE: workDir,
				FACTORY_SESSION_DIR: sessDir,
				FACTORY_BLOB_DIR: blobDir,
			},
			stdio: ["pipe", "pipe", "pipe"],
		});
		const lines = [];
		const rl = createInterface({ input: child.stdout });
		const done = new Promise((ok, no) => {
			rl.on("line", (l) => {
				const ev = JSON.parse(l);
				lines.push(ev);
				if (ev.type === "turn_end") ok();
			});
			rl.on("close", () => no(new Error("plugin exited without turn_end")));
		});
		child.stdin.write(`${JSON.stringify({ type: "turn", turn_id: "tu_1", session_id: "se_1", input, model: "m1" })}\n`);
		await done;
		child.stdin.end();
		const code = await new Promise((ok) => child.on("exit", ok));
		assert.equal(code, 0);
		return lines;
	};

	const customLines = await runPluginTurn("custom-echo-v1", "ping");
	assert.equal(customLines[0].type, "ready");
	assert.equal(customLines.find((e) => e.type === "turn_end").final_text, "echo:ping");

	const swapLines = await runPluginTurn("codex-cli-v1", "ping");
	assert.equal(swapLines.find((e) => e.type === "turn_end").final_text, "swapped");
});

test("exportFactoryConfig projects strict image/adapter/keeper keys and respects optional filter", () => {
	const baseImages = {
		"factory-harness-cli": "registry.example/factory-harness-cli:t1",
		"factory-harness-pi": "registry.example/factory-harness-pi:t1",
	};
	const core = new PluginRegistry({ rootDir: harnessRoot, env: {} }).exportFactoryConfig({ images: baseImages });
	assert.deepEqual(Object.keys(core).sort(), ["agy", "codex", "omo", "pi"]);
	for (const [name, entry] of Object.entries(core)) {
		assert.deepEqual(Object.keys(entry).sort(), ["adapter", "image", "keeper"]);
		assert.equal(entry.adapter[0], "/opt/factory-harness/plugin");
		assert.equal(entry.adapter[1], "run");
		assert.equal(entry.keeper[0], "/opt/factory-harness/plugin");
		assert.equal(entry.keeper[1], "keeper");
		assert.ok(entry.image.startsWith("registry.example/"), name);
	}

	assert.throws(
		() => new PluginRegistry({ rootDir: harnessRoot, includeOptional: true, env: {} }).exportFactoryConfig({ images: baseImages }),
		/missing image mapping for harness "claude"/,
	);
	const all = new PluginRegistry({ rootDir: harnessRoot, includeOptional: true, env: {} }).exportFactoryConfig({
		images: { ...baseImages, "factory-harness-claude": "registry.example/factory-harness-claude:t1" },
	});
	assert.deepEqual(Object.keys(all).sort(), ["agy", "claude", "codex", "omo", "pi"]);
	assert.deepEqual(all.claude.adapter, ["/opt/factory-harness/plugin", "run", "claude-cli-v1", "--include-optional"]);
	assert.deepEqual(all.claude.keeper, ["/opt/factory-harness/plugin", "keeper", "claude-cli-v1", "--include-optional"]);
});

test("readPiCredential accepts api_key or access_token and strips refresh tokens", () => {
	const dir = makeTmp();
	writeFileSync(join(dir, "auth.json"), JSON.stringify({ api_key: "sk-test", refresh_token: "ref-drop" }));
	const apiRes = readPiCredential({ FACTORY_LOGIN_DIR: dir });
	assert.equal(apiRes.kind, "credential");
	assert.deepEqual(apiRes.credential, { api_key: "sk-test" });

	writeFileSync(
		join(dir, "auth.json"),
		JSON.stringify({ access_token: "tok-test", refresh_token: "ref-drop", valid_until: new Date(Date.now() + 3600_000).toISOString() }),
	);
	const oauthRes = readPiCredential({ FACTORY_LOGIN_DIR: dir });
	assert.equal(oauthRes.kind, "credential");
	assert.deepEqual(oauthRes.credential, { access_token: "tok-test" });
});
