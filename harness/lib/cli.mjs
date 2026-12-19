#!/usr/bin/env node
import { spawn } from "node:child_process";
import { runKeeper } from "./keeper.mjs";
import { runAdapter } from "./protocol.mjs";
import { PluginRegistry } from "./registry.mjs";

const USAGE = `usage: plugin <command> [args]
  list [--include-optional] [--plugin-dir DIR]... [--json]
  inspect <ref> [--include-optional] [--plugin-dir DIR]...
  export-factory [--image REF=IMG]... [--plugin-bin PATH] [--include-optional] [--plugin-dir DIR]...
  run <ref> [--include-optional] [--plugin-dir DIR]...
  keeper <ref> [--include-optional] [--plugin-dir DIR]...`;

function parseArgs(argv) {
	const command = argv[0];
	const rest = argv.slice(1);
	const positionals = [];
	const extraDirs = [];
	const images = {};
	let includeOptional = false;
	let json = false;
	let pluginBin = "/opt/factory-harness/plugin";

	for (let i = 0; i < rest.length; i++) {
		const a = rest[i];
		if (a === "--include-optional") {
			includeOptional = true;
		} else if (a === "--json") {
			json = true;
		} else if (a === "--plugin-dir") {
			const v = rest[++i];
			if (!v) throw new Error("--plugin-dir requires a directory");
			extraDirs.push(v);
		} else if (a === "--image") {
			const pair = rest[++i];
			const eq = pair ? pair.indexOf("=") : -1;
			if (!pair || eq <= 0 || eq === pair.length - 1) {
				throw new Error("--image requires REF=IMAGE");
			}
			images[pair.slice(0, eq)] = pair.slice(eq + 1);
		} else if (a === "--plugin-bin") {
			const v = rest[++i];
			if (!v) throw new Error("--plugin-bin requires a path");
			pluginBin = v;
		} else if (a.startsWith("--")) {
			throw new Error(`unknown flag "${a}"`);
		} else {
			positionals.push(a);
		}
	}
	return { command, positionals, extraDirs, images, includeOptional, json, pluginBin };
}

function publicManifest(m) {
	const out = {
		schema_version: m.schema_version,
		id: m.id,
		harness: m.harness,
		aliases: m.aliases,
		tier: m.tier,
		enabled_by_default: m.enabled_by_default,
		protocol: m.protocol,
		runtime: m.runtime,
		entry: m.entry,
	};
	if (m.kind !== undefined) out.kind = m.kind;
	if (m.keeper !== undefined) out.keeper = m.keeper;
	if (m.auth !== undefined) out.auth = m.auth;
	if (m.model_format !== undefined) out.model_format = m.model_format;
	if (m.default_image_ref !== undefined) out.default_image_ref = m.default_image_ref;
	return out;
}

async function runExec(command) {
	const child = spawn(command[0], command.slice(1), { stdio: "inherit", env: process.env });
	const onTerm = (sig) => {
		try {
			child.kill(sig);
		} catch {}
	};
	process.on("SIGTERM", onTerm);
	process.on("SIGINT", onTerm);
	const code = await new Promise((resolveDone) => {
		child.on("close", (exitCode, sig) => {
			if (exitCode !== null) resolveDone(exitCode);
			else if (sig === "SIGINT") resolveDone(130);
			else if (sig === "SIGTERM") resolveDone(143);
			else resolveDone(1);
		});
		child.on("error", (err) => {
			console.error(err.message);
			resolveDone(127);
		});
	});
	process.off("SIGTERM", onTerm);
	process.off("SIGINT", onTerm);
	process.exit(code);
}

async function main() {
	const opts = parseArgs(process.argv.slice(2));
	if (!opts.command || opts.command === "help" || opts.command === "-h" || opts.command === "--help") {
		console.log(USAGE);
		return;
	}
	const registry = new PluginRegistry({ extraDirs: opts.extraDirs, includeOptional: opts.includeOptional });

	if (opts.command === "list") {
		const list = registry.list().map(publicManifest);
		if (opts.json) {
			process.stdout.write(`${JSON.stringify(list, null, 2)}\n`);
		} else {
			for (const m of list) {
				process.stdout.write(`${m.id}\t${m.harness}\t${m.tier}\t${m.runtime}\n`);
			}
		}
		return;
	}
	if (opts.command === "inspect") {
		const ref = opts.positionals[0];
		if (!ref) throw new Error("inspect requires <ref>");
		process.stdout.write(`${JSON.stringify(publicManifest(registry.resolve(ref)), null, 2)}\n`);
		return;
	}
	if (opts.command === "export-factory") {
		const cfg = registry.exportFactoryConfig({ images: opts.images, pluginBin: opts.pluginBin });
		process.stdout.write(`${JSON.stringify(cfg, null, 2)}\n`);
		return;
	}
	if (opts.command === "run") {
		const ref = opts.positionals[0];
		if (!ref) throw new Error("run requires <ref>");
		const loaded = await registry.loadAdapter(ref);
		if (loaded.runtime === "exec") {
			await runExec(loaded.command);
			return;
		}
		await runAdapter(loaded.runTurn);
		return;
	}
	if (opts.command === "keeper") {
		const ref = opts.positionals[0];
		if (!ref) throw new Error("keeper requires <ref>");
		const loaded = await registry.loadKeeper(ref);
		await runKeeper({ readCred: loaded.readCredential });
		return;
	}
	throw new Error(`unknown command "${opts.command}"\n${USAGE}`);
}

main().catch((err) => {
	console.error(`plugin: ${err?.message ?? err}`);
	process.exit(1);
});
