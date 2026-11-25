// A scripted OpenAI-compatible chat endpoint for the offline conformance run.
// It knows nothing of factory; it answers from the messages pi sends, so recall
// works only when pi really resent the conversation.
//
// - last message from the user: call the bash tool once (exercises tool events);
// - last message is a tool result: answer with every earlier user message, slowly
//   enough (in chunks) that an abort lands while the request is in flight.
import { createServer } from "node:http";

const port = Number(process.argv[2] || 0);
const text = (c) => (typeof c === "string" ? c : Array.isArray(c) ? c.map((p) => p.text ?? "").join("") : "");

const server = createServer((req, res) => {
	let body = "";
	req.on("data", (d) => (body += d));
	req.on("end", async () => {
		const r = JSON.parse(body || "{}");
		const msgs = r.messages ?? [];
		const last = msgs[msgs.length - 1] ?? {};
		const sys = msgs.filter((m) => m.role === "system" || m.role === "developer").map((m) => text(m.content)).join("\n");
		console.error(`fake-llm: model=${r.model} instructions=${(sys.match(/conformance-instructions-[a-z0-9-]*/g) ?? []).join(",")}`);
		res.writeHead(200, { "content-type": "text/event-stream" });
		const send = (o) => res.write(`data: ${JSON.stringify({ id: "x", object: "chat.completion.chunk", model: r.model, ...o })}\n\n`);
		const done = (reason) => {
			send({ choices: [{ index: 0, delta: {}, finish_reason: reason }], usage: { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 } });
			res.end("data: [DONE]\n\n");
		};
		if (last.role === "user") {
			send({ choices: [{ index: 0, delta: { role: "assistant", tool_calls: [{ index: 0, id: `call_${msgs.length}`, type: "function", function: { name: "bash", arguments: JSON.stringify({ command: "echo factory" }) } }] } }] });
			return done("tool_calls");
		}
		const said = msgs.filter((m) => m.role === "user").slice(0, -1).map((m) => text(m.content));
		const answer = said.length ? `Earlier you said: ${said.join(" | ")}` : "This is the first thing you said.";
		for (const part of answer.match(/.{1,40}/gs) ?? [answer]) {
			if (res.destroyed) return;
			send({ choices: [{ index: 0, delta: { content: part } }] });
			await new Promise((ok) => setTimeout(ok, 50));
		}
		done("stop");
	});
});
server.listen(port, "127.0.0.1", () => console.log(server.address().port));
