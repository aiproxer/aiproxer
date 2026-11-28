import json
import sys

import anthropic
import openai

KEY = "sdk-matrix-dummy-key"


def stream_text(frontend, client, request):
    text = []
    terminal = []
    if frontend == "chat":
        with client.chat.completions.create(**request, stream=True) as stream:
            for chunk in stream:
                for choice in chunk.choices:
                    text.append(choice.delta.content or "")
                    if choice.finish_reason:
                        terminal.append(choice.finish_reason)
    elif frontend == "responses":
        with client.responses.create(**request, stream=True) as stream:
            for event in stream:
                if event.type == "response.output_text.delta":
                    text.append(event.delta)
                if event.type == "response.completed":
                    terminal.append(event.response.status)
    else:
        with client.messages.create(**request, stream=True) as stream:
            for event in stream:
                if event.type == "content_block_delta" and event.delta.type == "text_delta":
                    text.append(event.delta.text)
                if event.type == "message_stop":
                    terminal.append(event.type)
    return {"text": "".join(text), "terminal": terminal}


def stream_tool(frontend, client, request):
    if frontend == "chat":
        with client.chat.completions.stream(**request) as stream:
            choice, = stream.get_final_completion().choices
            tool, = choice.message.tool_calls
            return {"id": tool.id, "name": tool.function.name,
                    "arguments": json.loads(tool.function.arguments), "terminal": choice.finish_reason}
    if frontend == "responses":
        with client.responses.stream(**request) as stream:
            response = stream.get_final_response()
            tool, = (item for item in response.output if item.type == "function_call")
            return {"id": tool.call_id, "name": tool.name,
                    "arguments": json.loads(tool.arguments), "terminal": response.status}
    with client.messages.stream(**request) as stream:
        message = stream.get_final_message()
        tool, = (block for block in message.content if block.type == "tool_use")
        return {"id": tool.id, "name": tool.name, "arguments": tool.input, "terminal": message.stop_reason}


def stream_custom_tool(client, request):
    added, delta_ids, deltas, done = [], [], [], []
    complete = None
    with client.responses.create(**request, stream=True) as stream:
        for event in stream:
            if event.type == "response.output_item.added" and event.item.type == "custom_tool_call":
                added.append([event.item.id, event.item.call_id])
            elif event.type == "response.custom_tool_call_input.delta":
                delta_ids.append(event.item_id)
                deltas.append(event.delta)
            elif event.type == "response.custom_tool_call_input.done":
                done.append([event.item_id, event.input])
            elif event.type == "response.completed":
                complete = event.response
    if complete is None:
        raise RuntimeError("Expected a completed custom tool response")
    tool, = (item for item in complete.output if item.type == "custom_tool_call")
    return {
        "item_id": tool.id, "call_id": tool.call_id, "name": tool.name, "input": tool.input,
        "response_id": complete.id, "terminal": complete.status, "added": added,
        "delta_ids": delta_ids, "delta_text": "".join(deltas), "done": done,
    }


def main(frontend, origin, mode, body, anthropic_version=None):
    request = json.loads(body)
    if anthropic_version is not None:
        request["extra_headers"] = {"anthropic-version": anthropic_version}
    client = (anthropic.Anthropic(base_url=origin, api_key=KEY) if frontend == "anthropic"
              else openai.OpenAI(base_url=origin + "/v1", api_key=KEY))
    with client:
        try:
            if mode == "custom-tool":
                return stream_custom_tool(client, request)
            if mode == "tool":
                return stream_tool(frontend, client, request)
            return stream_text(frontend, client, request)
        except (openai.BadRequestError, anthropic.BadRequestError) as error:
            if mode != "error":
                raise
            envelope = error.response.json()
            detail = envelope["error"]
            return {"status": error.status_code, "type": detail["type"],
                    "message": detail["message"], "envelope_type": envelope.get("type"),
                    "code": detail.get("code"), "param": detail.get("param")}


if __name__ == "__main__":
    print(json.dumps(main(*sys.argv[1:])))
