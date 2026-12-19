import { dirname, isAbsolute, relative, resolve } from "node:path";
import { createInterface } from "node:readline";
import { classifyFailure, killGroup, SessionStore, spawnGroup } from "./protocol.mjs";

const ID_RE = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const ALLOWED_TOP_KEYS = new Set([
	"schema_version",
	"id",
	"harness",
	"aliases",
	"tier",
	"enabled_by_default",
	"protocol",
	"runtime",
	"kind",
	"entry",
	"keeper",
	"auth",
	"model_format",
	"default_image_ref",
]);
const ALLOWED_AUTH_KEYS = new Set(["modes", "env_keys", "credential_file"]);
const ALLOWED_TIERS = new Set(["core", "optional"]);
const ALLOWED_RUNTIMES = new Set(["module", "exec"]);
const ALLOWED_KINDS = new Set(["cli", "sdk", "custom"]);
const ALLOWED_AUTH_MODES = new Set(["oauth_keeper", "api_key", "env", "none"]);
const ALLOWED_MODEL_FORMATS = new Set(["opaque", "provider/id"]);

function isPlainObject(v) {
	return v !== null && typeof v === "object" && !Array.isArray(v);
}

function hasNul(s) {
	return s.includes("\0");
}

function resolveContainedPath(pluginDir, rel, field) {
	if (typeof rel !== "string" || rel.length === 0 || hasNul(rel)) {
		throw new Error(`plugin manifest ${field}: must be a non-empty relative path`);
	}
	if (isAbsolute(rel)) {
		throw new Error(`plugin manifest ${field}: must be relative to plugin directory`);
	}
	const full = resolve(pluginDir, rel);
	const back = relative(pluginDir, full);
	if (!back || back === ".." || back.startsWith("../") || isAbsolute(back)) {
		throw new Error(`plugin manifest ${field}: path escapes plugin directory`);
	}
	return full;
}

function freezeDeep(value) {
	if (!value || typeof value !== "object") return value;
	if (Object.isFrozen(value)) return value;
	for (const v of Object.values(value)) freezeDeep(v);
	return Object.freeze(value);
}

export function parsePluginManifest(raw, manifestPath) {
	if (!isPlainObject(raw)) {
		throw new Error(`plugin manifest (${manifestPath}): must be a JSON object`);
	}
	for (const key of Object.keys(raw)) {
		if (!ALLOWED_TOP_KEYS.has(key)) {
			throw new Error(`plugin manifest (${manifestPath}): unknown key "${key}"`);
		}
	}
	if (raw.schema_version !== 1) {
		throw new Error(`plugin manifest (${manifestPath}): schema_version must be 1`);
	}
	if (typeof raw.id !== "string" || !ID_RE.test(raw.id)) {
		throw new Error(`plugin manifest (${manifestPath}): invalid id`);
	}
	if (typeof raw.harness !== "string" || !ID_RE.test(raw.harness)) {
		throw new Error(`plugin manifest (${manifestPath}): invalid harness`);
	}
	if (!ALLOWED_TIERS.has(raw.tier)) {
		throw new Error(`plugin manifest (${manifestPath}): tier must be "core" or "optional"`);
	}
	if (typeof raw.enabled_by_default !== "boolean") {
		throw new Error(`plugin manifest (${manifestPath}): enabled_by_default must be a boolean`);
	}
	if (raw.protocol !== 1) {
		throw new Error(`plugin manifest (${manifestPath}): protocol must be 1`);
	}
	if (!ALLOWED_RUNTIMES.has(raw.runtime)) {
		throw new Error(`plugin manifest (${manifestPath}): runtime must be "module" or "exec"`);
	}
	if (raw.kind !== undefined && !ALLOWED_KINDS.has(raw.kind)) {
		throw new Error(`plugin manifest (${manifestPath}): invalid kind`);
	}
	if (raw.model_format !== undefined && !ALLOWED_MODEL_FORMATS.has(raw.model_format)) {
		throw new Error(`plugin manifest (${manifestPath}): invalid model_format`);
	}
	if (raw.default_image_ref !== undefined && (typeof raw.default_image_ref !== "string" || !ID_RE.test(raw.default_image_ref))) {
		throw new Error(`plugin manifest (${manifestPath}): invalid default_image_ref`);
	}

	let aliases = [];
	if (raw.aliases !== undefined) {
		if (!Array.isArray(raw.aliases)) {
			throw new Error(`plugin manifest (${manifestPath}): aliases must be an array`);
		}
		const seen = new Set();
		for (const item of raw.aliases) {
			if (typeof item !== "string" || !ID_RE.test(item)) {
				throw new Error(`plugin manifest (${manifestPath}): invalid alias`);
			}
			if (seen.has(item)) {
				throw new Error(`plugin manifest (${manifestPath}): duplicate alias "${item}"`);
			}
			seen.add(item);
		}
		aliases = [...raw.aliases];
	}

	let auth;
	if (raw.auth !== undefined) {
		if (!isPlainObject(raw.auth)) {
			throw new Error(`plugin manifest (${manifestPath}): auth must be an object`);
		}
		for (const key of Object.keys(raw.auth)) {
			if (!ALLOWED_AUTH_KEYS.has(key)) {
				throw new Error(`plugin manifest (${manifestPath}): unknown auth key "${key}"`);
			}
		}
		if (!Array.isArray(raw.auth.modes) || !raw.auth.modes.every((m) => ALLOWED_AUTH_MODES.has(m))) {
			throw new Error(`plugin manifest (${manifestPath}): auth.modes must be valid mode strings`);
		}
		if (typeof raw.auth.credential_file !== "boolean") {
			throw new Error(`plugin manifest (${manifestPath}): auth.credential_file must be a boolean`);
		}
		let envKeys;
		if (raw.auth.env_keys !== undefined) {
			if (!Array.isArray(raw.auth.env_keys) || !raw.auth.env_keys.every((k) => typeof k === "string" && k.length > 0 && !hasNul(k))) {
				throw new Error(`plugin manifest (${manifestPath}): auth.env_keys must be non-empty strings`);
			}
			envKeys = [...raw.auth.env_keys];
		}
		auth = {
			modes: [...raw.auth.modes],
			credential_file: raw.auth.credential_file,
			...(envKeys !== undefined ? { env_keys: envKeys } : {}),
		};
	}

	const absManifestPath = resolve(manifestPath);
	const pluginDir = dirname(absManifestPath);
	const entryPath = resolveContainedPath(pluginDir, raw.entry, "entry");
	const keeperPath = raw.keeper !== undefined ? resolveContainedPath(pluginDir, raw.keeper, "keeper") : null;

	const out = {
		schema_version: 1,
		id: raw.id,
		harness: raw.harness,
		aliases,
		tier: raw.tier,
		enabled_by_default: raw.enabled_by_default,
		protocol: 1,
		runtime: raw.runtime,
		entry: raw.entry,
		manifestPath: absManifestPath,
		pluginDir,
		entryPath,
		keeperPath,
	};
	if (raw.kind !== undefined) out.kind = raw.kind;
	if (raw.keeper !== undefined) out.keeper = raw.keeper;
	if (auth !== undefined) out.auth = auth;
	if (raw.model_format !== undefined) out.model_format = raw.model_format;
	if (raw.default_image_ref !== undefined) out.default_image_ref = raw.default_image_ref;
	return freezeDeep(out);
}

export function validatePluginModule(mod, manifest) {
	const fn =
		typeof mod?.runTurn === "function"
			? mod.runTurn
			: typeof mod?.default?.runTurn === "function"
				? mod.default.runTurn
				: typeof mod?.plugin?.runTurn === "function"
					? mod.plugin.runTurn
					: null;
	if (!fn) {
		throw new Error(`plugin "${manifest.id}": entry module must export runTurn(cmd, emitter, ctx)`);
	}
	return { runtime: "module", manifest, runTurn: fn };
}

export function validateKeeperModule(mod, manifest) {
	const fn =
		typeof mod?.readCredential === "function"
			? mod.readCredential
			: typeof mod?.default?.readCredential === "function"
				? mod.default.readCredential
				: null;
	if (!fn) {
		throw new Error(`plugin "${manifest.id}": keeper module must export readCredential(env)`);
	}
	return { manifest, readCredential: fn };
}

export function createCliTurnRunner(spec) {
	const {
		namespace,
		binEnv,
		defaultBin,
		stdinMode = "ignore",
		buildArgs,
		prepareEnv,
		createState,
		handleEvent,
		failOnErrLines = false,
	} = spec;

	return async function runCliTurn(cmd, emitter, ctx) {
		const bin = (binEnv && ctx.env[binEnv]) || defaultBin;
		const sessions = new SessionStore(ctx.sessionRoot, namespace);
		const resumeId = sessions.get(cmd.session_id);
		const args = buildArgs(cmd, ctx, resumeId);
		const prepared = prepareEnv ? prepareEnv(ctx.env, ctx.sessionRoot) : { env: ctx.env };
		const childEnv = prepared && typeof prepared === "object" && "env" in prepared ? prepared.env : prepared;
		const cleanup = typeof prepared?.cleanup === "function" ? prepared.cleanup : () => {};

		emitter.context({
			model: cmd.model,
			system_prompt: cmd.instructions || "",
		});

		const state = createState({ cmd, ctx, sessions, resumeId });

		try {
			const child = spawnGroup(bin, args, {
				cwd: ctx.workspace,
				env: childEnv,
				stdin: stdinMode === "prompt" ? "pipe" : "ignore",
			});
			const onAbort = () => {
				void killGroup(child, 1500);
			};
			if (ctx.signal.aborted) {
				await killGroup(child, 500);
				emitter.endTurn("aborted");
				return;
			}
			ctx.signal.addEventListener("abort", onAbort, { once: true });

			if (stdinMode === "prompt") {
				child.stdin.write(cmd.input ?? "");
				child.stdin.end();
			}

			const stderrLines = [];
			const errRl = createInterface({ input: child.stderr });
			errRl.on("line", (line) => {
				if (line) stderrLines.push(line);
			});

			const outRl = createInterface({ input: child.stdout });
			outRl.on("line", (line) => {
				const t = line.trim();
				if (!t) return;
				try {
					handleEvent(JSON.parse(t), emitter, state);
				} catch {
					state.errLines.push(t);
				}
			});

			const exitCode = await new Promise((resolveDone) => {
				child.on("close", (code, sig) => resolveDone(code ?? (sig ? 130 : 1)));
				child.on("error", (err) => {
					state.errLines.push(err.message);
					resolveDone(127);
				});
			});
			ctx.signal.removeEventListener("abort", onAbort);
			outRl.close();
			errRl.close();

			if (ctx.signal.aborted) {
				emitter.endTurn("aborted");
				return;
			}
			if (!emitter.ended) {
				const failedByErr = failOnErrLines && state.errLines.length > 0;
				if (exitCode === 0 && !failedByErr) {
					if (emitter.openStep === 0 && (emitter.stepCount === 0 || !failOnErrLines)) emitter.startStep();
					if (emitter.openStep !== 0) {
						emitter.endStep({
							text: state.stepText || state.lastText,
							reasoning: state.stepReasoning,
							usage: state.lastUsage,
							model: cmd.model,
						});
					}
					emitter.endTurn("completed", { final_text: state.lastText });
				} else {
					const detail = [...state.errLines, ...stderrLines].join("\n");
					const info = classifyFailure(detail, exitCode || 1);
					emitter.endTurn(info.outcome, info);
				}
			}
		} finally {
			cleanup();
		}
	};
}
