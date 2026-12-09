// A scripted stand-in for the Anthropic Messages API, run by assistant.e2e.ts: it replays the tool calls
// the driver posts for a scenario and records every request, so no provider is called and no key is used.
import http from "node:http";

const scripts = new Map();
const calls = [];

const textOf = (content) =>
  typeof content === "string"
    ? content
    : Array.isArray(content)
      ? content.map((block) => block.text ?? "").join("")
      : "";

function reply(body) {
  // The agent's language check asks for structured output.
  if (body.output_config?.format) {
    return {
      content: [{ type: "text", text: JSON.stringify({ language: "English", code: "EN", ambiguous: false }) }],
      stop: "end_turn",
    };
  }
  const first = body.messages.find((message) => message.role === "user");
  const steps = scripts.get(/scenario:(\w+)/.exec(textOf(first?.content))?.[1]) ?? [];
  const step = body.messages.filter((message) => message.role === "assistant").length;
  const content = (steps[step] ?? [{ type: "text", text: "Nothing more to read." }]).map((block, index) =>
    block.type === "tool_use" ? { ...block, id: `toolu_${calls.length}_${index}` } : block,
  );
  return { content, stop: content.some((block) => block.type === "tool_use") ? "tool_use" : "end_turn" };
}

http
  .createServer(async (request, response) => {
    let raw = "";
    for await (const chunk of request) raw += chunk;
    if (request.method === "POST" && request.url === "/_script") {
      const { name, steps } = JSON.parse(raw);
      scripts.set(name, steps);
      return response.end("{}");
    }
    if (request.url === "/_calls") return response.end(JSON.stringify(calls));
    if (request.method !== "POST" || !request.url.startsWith("/v1/messages")) {
      response.statusCode = 404;
      return response.end();
    }
    const body = JSON.parse(raw);
    calls.push(body);
    const { content, stop } = reply(body);
    const message = {
      id: `msg_${calls.length}`,
      type: "message",
      role: "assistant",
      model: body.model,
      content,
      stop_reason: stop,
      stop_sequence: null,
      usage: { input_tokens: 1, output_tokens: 1 },
    };
    if (!body.stream) {
      response.setHeader("content-type", "application/json");
      return response.end(JSON.stringify(message));
    }
    response.setHeader("content-type", "text/event-stream");
    const send = (type, data) => response.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...data })}\n\n`);
    send("message_start", { message: { ...message, content: [], stop_reason: null } });
    content.forEach((block, index) => {
      if (block.type === "text") {
        send("content_block_start", { index, content_block: { type: "text", text: "" } });
        send("content_block_delta", { index, delta: { type: "text_delta", text: block.text } });
      } else {
        send("content_block_start", { index, content_block: { ...block, input: {} } });
        send("content_block_delta", {
          index,
          delta: { type: "input_json_delta", partial_json: JSON.stringify(block.input) },
        });
      }
      send("content_block_stop", { index });
    });
    send("message_delta", { delta: { stop_reason: stop, stop_sequence: null }, usage: { output_tokens: 1 } });
    send("message_stop", {});
    response.end();
  })
  .listen(8080);
