import Anthropic from "@anthropic-ai/sdk";
import OpenAI from "openai";

type ChatRequest = Omit<OpenAI.Chat.ChatCompletionCreateParamsStreaming, "stream">;
type ResponsesRequest = Omit<OpenAI.Responses.ResponseCreateParamsStreaming, "stream">;
type MessagesRequest = Omit<Anthropic.Messages.MessageCreateParamsStreaming, "stream">;

const [frontend, origin, mode, body, anthropicVersion] = process.argv.slice(2);
const apiKey = "sdk-matrix-dummy-key";

async function streamCustomTool(client: OpenAI, request: ResponsesRequest) {
  const added: [string | undefined, string][] = [];
  const deltaIds: string[] = [];
  const deltas: string[] = [];
  const done: [string, string][] = [];
  let complete: OpenAI.Responses.Response | undefined;
  const stream = await client.responses.create({ ...request, stream: true });
  for await (const event of stream) {
    if (event.type === "response.output_item.added" && event.item.type === "custom_tool_call") {
      added.push([event.item.id, event.item.call_id]);
    } else if (event.type === "response.custom_tool_call_input.delta") {
      deltaIds.push(event.item_id);
      deltas.push(event.delta);
    } else if (event.type === "response.custom_tool_call_input.done") {
      done.push([event.item_id, event.input]);
    } else if (event.type === "response.completed") {
      complete = event.response;
    }
  }
  if (!complete) throw new Error("Expected a completed custom tool response");
  const tools = complete.output.filter(item => item.type === "custom_tool_call");
  if (tools.length !== 1) throw new Error("Expected one Responses custom tool call");
  const [tool] = tools;
  return {
    item_id: tool.id, call_id: tool.call_id, name: tool.name, input: tool.input,
    response_id: complete.id, terminal: complete.status, added,
    delta_ids: deltaIds, delta_text: deltas.join(""), done,
  };
}

async function run() {
  const text: string[] = [];
  const terminal: string[] = [];

  switch (frontend) {
    case "chat": {
      const client = new OpenAI({ baseURL: origin + "/v1", apiKey });
      const request = JSON.parse(body) as ChatRequest;
      if (mode === "tool") {
        const completion = await client.chat.completions.stream(request).finalChatCompletion();
        const [choice] = completion.choices;
        const tools = choice.message.tool_calls ?? [];
        const [tool] = tools;
        if (completion.choices.length !== 1 || tools.length !== 1 || tool.type !== "function") {
          throw new Error("Expected one function call in one Chat Completions choice");
        }
        return { id: tool.id, name: tool.function.name,
          arguments: JSON.parse(tool.function.arguments), terminal: choice.finish_reason };
      }
      const stream = await client.chat.completions.create({ ...request, stream: true });
      for await (const chunk of stream) {
        for (const choice of chunk.choices) {
          text.push(choice.delta.content ?? "");
          if (choice.finish_reason) terminal.push(choice.finish_reason);
        }
      }
      break;
    }
    case "responses": {
      const client = new OpenAI({ baseURL: origin + "/v1", apiKey });
      const request = JSON.parse(body) as ResponsesRequest;
      if (mode === "custom-tool") return streamCustomTool(client, request);
      if (mode === "tool") {
        const response = await client.responses.stream(request).finalResponse();
        const tools = response.output.filter(item => item.type === "function_call");
        if (tools.length !== 1) throw new Error("Expected one Responses function call");
        const [tool] = tools;
        return { id: tool.call_id, name: tool.name,
          arguments: JSON.parse(tool.arguments), terminal: response.status };
      }
      const stream = await client.responses.create({ ...request, stream: true });
      for await (const event of stream) {
        if (event.type === "response.output_text.delta") text.push(event.delta);
        if (event.type === "response.completed") terminal.push(event.response.status ?? "<missing status>");
      }
      break;
    }
    case "anthropic": {
      const client = new Anthropic({ baseURL: origin, apiKey });
      const request = JSON.parse(body) as MessagesRequest;
      if (mode === "tool") {
        const message = await client.messages.stream(request).finalMessage();
        const tools = message.content.filter(block => block.type === "tool_use");
        if (tools.length !== 1) throw new Error("Expected one Messages tool call");
        const [tool] = tools;
        return { id: tool.id, name: tool.name, arguments: tool.input, terminal: message.stop_reason };
      }
      const options = anthropicVersion ? { headers: { "anthropic-version": anthropicVersion } } : undefined;
      const stream = await client.messages.create({ ...request, stream: true }, options);
      for await (const event of stream) {
        if (event.type === "content_block_delta" && event.delta.type === "text_delta") {
          text.push(event.delta.text);
        }
        if (event.type === "message_stop") terminal.push(event.type);
      }
      break;
    }
    default:
      throw new Error(`unknown frontend: ${frontend}`);
  }
  return { text: text.join(""), terminal };
}

try {
  console.log(JSON.stringify(await run()));
} catch (error) {
  if (mode !== "error") throw error;
  if (error instanceof OpenAI.BadRequestError) {
    const detail = error.error as { type: string; message: string; code?: string; param?: string };
    console.log(JSON.stringify({ status: error.status, type: detail.type,
      message: detail.message, envelope_type: null, code: detail.code, param: detail.param }));
  } else if (error instanceof Anthropic.BadRequestError) {
    const envelope = error.error as Anthropic.ErrorResponse;
    console.log(JSON.stringify({ status: error.status, type: envelope.error.type,
      message: envelope.error.message, envelope_type: envelope.type }));
  } else {
    throw error;
  }
}
