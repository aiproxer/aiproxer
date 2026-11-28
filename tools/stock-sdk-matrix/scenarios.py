"""SDK requests and assertions for the stock client interoperability scenarios."""

import json

from fixtures import (
    CUSTOM_CALL_ID, CUSTOM_FORMAT, CUSTOM_INPUT, CUSTOM_ITEM_ID, CUSTOM_NAME, CUSTOM_RESULT,
    REPLY, TOOL_ARGS, TOOL_DESCRIPTION, TOOL_NAME, TOOL_RESULT, TOOL_SCHEMA,
    custom_tool_fixture, stream_fixture, tool_fixture,
)

SCENARIOS = (
    "streaming-text", "leading-instructions", "multi-turn", "tool-replay", "invalid-request",
    "bare-model", "custom-tool-replay", "anthropic-controls", "anthropic-controls-cross",
    "chat-controls", "chat-multiple-choices",
)
TERMINAL = {"chat": ["stop"], "responses": ["completed"], "anthropic": ["message_stop"]}
TOOL_TERMINAL = {"chat": "tool_calls", "responses": "completed", "anthropic": "tool_use"}
INSTRUCTION = "Answer in complete sentences."
LEGACY_THINKING_MODEL = "claude-sonnet-4-5-20250929"


def applies(name, frontend, protocol):
    if name == "custom-tool-replay":
        return frontend == "responses" and protocol in ("responses", "chat")
    if name == "anthropic-controls":
        return frontend == protocol == "anthropic"
    if name in ("chat-controls", "chat-multiple-choices"):
        return frontend == protocol == "chat"
    if name == "anthropic-controls-cross":
        return frontend == "anthropic" and protocol == "gemini"
    return True


def expect(actual, expected):
    if actual != expected:
        raise AssertionError(f"got {actual!r}, expected {expected!r}")


def messages(history):
    return [{"role": role, "content": text} for role, text in history]


def text_request(frontend, model, history, instruction=None):
    items = messages(history)
    if frontend == "chat":
        if instruction:
            items = messages([("system", instruction)]) + items
        return {"model": model, "messages": items}
    if frontend == "responses":
        if instruction:
            items = messages([("developer", instruction)]) + items
        return {"model": model, "input": history[0][1] if len(history) == 1 and not instruction else items}
    body = {"model": model, "messages": items, "max_tokens": 64}
    if instruction:
        body["system"] = instruction
    return body


def tool_request(frontend, model, history, tool=None):
    body = text_request(frontend, model, history)
    details = {"name": TOOL_NAME, "description": TOOL_DESCRIPTION}
    if frontend == "chat":
        body["tools"] = [{"type": "function", "function": {
            **details, "parameters": TOOL_SCHEMA, "strict": True,
        }}]
        if tool:
            body["messages"] += [
                {"role": "assistant", "tool_calls": [{
                    "type": "function", "id": tool["id"],
                    "function": {"name": tool["name"], "arguments": json.dumps(tool["arguments"])},
                }]},
                {"role": "tool", "tool_call_id": tool["id"], "content": TOOL_RESULT},
            ]
    elif frontend == "responses":
        body["input"] = messages(history)
        body["tools"] = [{"type": "function", **details, "parameters": TOOL_SCHEMA, "strict": True}]
        if tool:
            body["input"] += [
                {"type": "function_call", "call_id": tool["id"], "name": tool["name"],
                 "arguments": json.dumps(tool["arguments"])},
                {"type": "function_call_output", "call_id": tool["id"], "output": TOOL_RESULT},
            ]
    else:
        body["tools"] = [{**details, "input_schema": TOOL_SCHEMA}]
        if tool:
            body["messages"] += [
                {"role": "assistant", "content": [{
                    "type": "tool_use", "id": tool["id"], "name": tool["name"], "input": tool["arguments"],
                }]},
                {"role": "user", "content": [{
                    "type": "tool_result", "tool_use_id": tool["id"], "content": TOOL_RESULT,
                }]},
            ]
    return body


def check_history(protocol, frontend, body, history, instruction=None):
    if protocol == "gemini":
        if instruction:
            expect(body["systemInstruction"]["parts"], [{"text": instruction}])
        expect(body["contents"], [
            {"role": "model" if role == "assistant" else role, "parts": [{"text": text}]}
            for role, text in history
        ])
        return
    if protocol == "anthropic":
        if instruction:
            expect(body["system"], [{"type": "text", "text": instruction}])
        expect([(item["role"], item["content"]) for item in body["messages"]], [
            (role, [{"type": "text", "text": text}]) for role, text in history
        ])
        return
    if instruction and protocol == "responses" and frontend == "anthropic":
        expect(body["instructions"], instruction)
    elif instruction:
        history = [("system", instruction), *history]
    field = "input" if protocol == "responses" else "messages"
    expect([(item["role"], item["content"]) for item in body[field]], history)


def check_tool_declaration(protocol, body):
    if protocol == "chat":
        tool, = body["tools"]
        tool = tool["function"]
    elif protocol == "gemini":
        group, = body["tools"]
        tool, = group["functionDeclarations"]
    else:
        tool, = body["tools"]
    expect(tool["name"], TOOL_NAME)
    expect(tool["description"], TOOL_DESCRIPTION)
    schema_field = {"anthropic": "input_schema", "gemini": "parametersJsonSchema"}.get(protocol, "parameters")
    expect(tool[schema_field], TOOL_SCHEMA)


def check_tool_history(protocol, body, history, client_id):
    """Check that the ordered call and result still correlate after translation."""
    if protocol == "chat":
        first, call_message, tool_result = body["messages"]
        tool, = call_message["tool_calls"]
        expect(call_message["role"], "assistant")
        expect(tool_result["role"], "tool")
        expect(first, messages(history)[0])
        call_id, result_id = tool["id"], tool_result["tool_call_id"]
        name, arguments, result = tool["function"]["name"], json.loads(tool["function"]["arguments"]), tool_result["content"]
    elif protocol == "responses":
        first, call, output = body["input"]
        expect((first["role"], first["content"]), history[0])
        expect((call["type"], output["type"]), ("function_call", "function_call_output"))
        call_id, result_id = call["call_id"], output["call_id"]
        name, arguments, result = call["name"], json.loads(call["arguments"]), output["output"]
    elif protocol == "anthropic":
        first, call_message, result_message = body["messages"]
        expect((first["role"], first["content"]), ("user", [{"type": "text", "text": history[0][1]}]))
        expect((call_message["role"], result_message["role"]), ("assistant", "user"))
        call, = call_message["content"]
        output, = result_message["content"]
        expect((call["type"], output["type"]), ("tool_use", "tool_result"))
        call_id, result_id = call["id"], output["tool_use_id"]
        result_block, = output["content"]
        expect(result_block["type"], "text")
        name, arguments, result = call["name"], call["input"], result_block["text"]
    else:
        first, call_message, result_message = body["contents"]
        expect(first, {"role": "user", "parts": [{"text": history[0][1]}]})
        expect((call_message["role"], result_message["role"]), ("model", "user"))
        call_part, = call_message["parts"]
        result_part, = result_message["parts"]
        call, output = call_part["functionCall"], result_part["functionResponse"]
        call_id, result_id = call["id"], output["id"]
        expect(output["name"], TOOL_NAME)
        name, arguments, result = call["name"], call["args"], output["response"]
    expect(call_id, client_id)
    expect(result_id, client_id)
    expect(name, TOOL_NAME)
    expect(arguments, TOOL_ARGS)
    expect(result, json.loads(TOOL_RESULT) if protocol == "gemini" else TOOL_RESULT)


def check_error(frontend, result):
    expect(result["status"], 400)
    expect(result["type"], "invalid_request_error")
    expect(result["envelope_type"], "error" if frontend == "anthropic" else None)
    if not isinstance(result["message"], str) or not result["message"].strip():
        raise AssertionError(f"invalid error message: {result['message']!r}")


def scenario(name, frontend, protocol, model, native_model, runtime, request):
    if name == "invalid-request":
        result, _ = request("error", text_request(frontend, model, []), None)
        check_error(frontend, result)
        return

    history = [("user", f"Preserve this SDK request from {runtime}/{frontend}.")]
    if name == "chat-multiple-choices":
        body = {**text_request(frontend, model, history), "n": 2}
        result, _ = request("error", body, None)
        check_error(frontend, result)
        expect((result["code"], result["param"]), ("unsupported_parameter", "n"))
        return
    text_wire = stream_fixture(protocol, native_model)
    expected_reply = {"text": REPLY, "terminal": TERMINAL[frontend]}
    if name == "chat-controls":
        check_chat_controls(model, history, text_wire, expected_reply, request)
        return
    if name == "custom-tool-replay":
        check_custom_replay(protocol, model, native_model, history, expected_reply, request)
        return
    if name in ("anthropic-controls", "anthropic-controls-cross"):
        check_anthropic_controls(protocol, model, history, text_wire, expected_reply, request)
        return
    if name == "tool-replay":
        tool, captured = request("tool", tool_request(frontend, model, history), tool_fixture(protocol, native_model))
        check_history(protocol, frontend, captured, history)
        check_tool_declaration(protocol, captured)
        expect(tool["name"], TOOL_NAME)
        expect(tool["arguments"], TOOL_ARGS)
        expect(tool["terminal"], TOOL_TERMINAL[frontend])
        if not isinstance(tool["id"], str) or not tool["id"]:
            raise AssertionError("SDK did not decode a tool call ID")
        reply, captured = request("text", tool_request(frontend, model, history, tool), text_wire)
        check_tool_declaration(protocol, captured)
        check_tool_history(protocol, captured, history, tool["id"])
    else:
        instruction = INSTRUCTION if name == "leading-instructions" else None
        reply, captured = request("text", text_request(frontend, model, history, instruction), text_wire)
        check_history(protocol, frontend, captured, history, instruction)
        if name == "multi-turn":
            expect(reply, expected_reply)
            history += [("assistant", reply["text"]), ("user", "Preserve the next turn as well.")]
            reply, captured = request("text", text_request(frontend, model, history), text_wire)
            check_history(protocol, frontend, captured, history)
    expect(reply, expected_reply)


# Create Responses custom tools, custom_tool_call and custom_tool_call_output.
# https://developers.openai.com/api/reference/resources/responses/methods/create
# Chat function call and tool result shape used by the approved projection.
# https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
def check_custom_replay(protocol, model, native_model, history, expected_reply, request):
    custom = {"type": "custom", "name": CUSTOM_NAME, "format": CUSTOM_FORMAT}
    first = {"model": model, "input": messages(history), "tools": [custom], "store": protocol == "chat"}
    tool, captured = request("custom-tool", first, custom_tool_fixture(protocol, native_model))
    item_id = CUSTOM_ITEM_ID if protocol == "responses" else f"ctc_{CUSTOM_CALL_ID}"
    expect(tool["item_id"], item_id)
    expect(tool["call_id"], CUSTOM_CALL_ID)
    expect(tool["name"], CUSTOM_NAME)
    expect(tool["input"], CUSTOM_INPUT)
    expect(tool["terminal"], "completed")
    expect(tool["added"], [[item_id, CUSTOM_CALL_ID]])
    expect(sorted(set(tool["delta_ids"])), [item_id])
    expect(tool["delta_text"], CUSTOM_INPUT)
    expect(tool["done"], [[item_id, CUSTOM_INPUT]])
    if not tool["response_id"]:
        raise AssertionError("SDK did not decode the custom turn's response ID")
    check_history(protocol, "responses", captured, history)
    check_custom_declaration(protocol, captured, custom)

    call = {"type": "custom_tool_call", "id": tool["item_id"], "call_id": tool["call_id"],
            "name": tool["name"], "input": tool["input"]}
    output = {"type": "custom_tool_call_output", "id": "cto_matrix_result",
              "call_id": tool["call_id"], "output": CUSTOM_RESULT}
    second = {**first, "input": [*first["input"], call, output]}
    reply, captured = request("text", second, stream_fixture(protocol, native_model))
    expect(reply, expected_reply)
    check_custom_declaration(protocol, captured, custom)
    if protocol == "responses":
        head, sent_call, sent_output = captured["input"]
        expect((head["role"], head["content"]), history[0])
        expect(sent_call, call)
        expect(sent_output, output)
    else:
        head, assistant, result = captured["messages"]
        expect(head, messages(history)[0])
        expect(assistant["role"], "assistant")
        fn, = assistant["tool_calls"]
        expect((fn["type"], fn["id"], fn["function"]["name"]), ("function", CUSTOM_CALL_ID, CUSTOM_NAME))
        expect(json.loads(fn["function"]["arguments"]), {"input": CUSTOM_INPUT})
        expect(result, {"role": "tool", "tool_call_id": CUSTOM_CALL_ID, "content": CUSTOM_RESULT})


def check_custom_declaration(protocol, captured, native):
    if protocol == "responses":
        expect(captured["tools"], [native])
        expect(captured["store"], False)
    else:
        expect(captured["tools"], [{"type": "function", "function": {
            "name": CUSTOM_NAME, "strict": True,
            "parameters": {"type": "object", "properties": {"input": {"type": "string"}},
                           "required": ["input"], "additionalProperties": False},
        }}])


# Messages legacy thinking/sampling compatibility, with budget < max_tokens.
# https://platform.claude.com/docs/en/api/http/messages
# https://platform.claude.com/docs/en/build-with-claude/thinking#sampling-parameters
# https://platform.claude.com/docs/en/api/versioning?version=2026-10-21#version-history
# Gemini GenerationConfig.stopSequences.
# https://ai.google.dev/api/generate-content#GenerationConfig
def check_anthropic_controls(protocol, model, history, fixture, expected_reply, request):
    stops = ["STOP_MATRIX", "SECOND_MATRIX_STOP"]
    body = {**text_request("anthropic", model, history), "stop_sequences": stops}
    if protocol == "gemini":
        reply, captured = request("text", body, fixture)
        expect(captured["generationConfig"]["stopSequences"], stops)
        expect(reply, expected_reply)
        return

    body["metadata"] = {"user_id": "matrix_fixture_user"}
    thinking = {"type": "enabled", "budget_tokens": 1024}
    reply, captured = request("text", {**body, "max_tokens": 2048, "thinking": thinking}, fixture)
    expect(reply, expected_reply)
    expect(captured["max_tokens"], 2048)
    expect(captured["thinking"], thinking)
    expect(captured["stop_sequences"], stops)
    expect("top_k" in captured, False)
    expect(captured["metadata"], body["metadata"])

    legacy_sampling = {**body, "top_k": 7}
    result, _ = request("error", legacy_sampling, None, anthropic_version="2026-10-21")
    check_error("anthropic", result)
    expect("top_k" in result["message"] and "2026-10-21" in result["message"], True)

    reply, captured = request("text", legacy_sampling, fixture, anthropic_version="2023-06-01")
    expect(reply, expected_reply)
    expect(captured["top_k"], 7)
    expect(captured["stop_sequences"], stops)
    expect("thinking" in captured, False)
    expect(captured["metadata"], body["metadata"])


# Chat Create request fields, including explicit zero values and message name.
# https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
def check_chat_controls(model, history, fixture, expected_reply, request):
    controls = {
        "stop": ["STOP_CHAT_MATRIX"],
        "seed": 0,
        "frequency_penalty": 0,
        "presence_penalty": 0,
        "logit_bias": {"42": 0, "314": -3},
    }
    body = {**text_request("chat", model, history), **controls}
    body["messages"][0]["name"] = "matrix_client"
    reply, captured = request("text", body, fixture)
    expect(reply, expected_reply)
    expect({name: captured[name] for name in controls}, controls)
    expect(captured["messages"], body["messages"])
