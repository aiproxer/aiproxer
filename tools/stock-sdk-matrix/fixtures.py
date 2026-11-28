"""Provider wire fixtures for the stock SDK matrix."""

import json

DELTAS = ("Stock SDK ", "stream received.")
REPLY = "".join(DELTAS)


def sse(data):
    event = f"event: {data['type']}\n" if "type" in data else ""
    return event + "data: " + json.dumps(data) + "\n\n"


# Chat completion chunks and finish_reason.
# https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
def chat_stream(model):
    def chunk(delta, finish=None):
        return {
            "id": "chatcmpl-matrix", "object": "chat.completion.chunk",
            "created": 1, "model": model,
            "choices": [{"index": 0, "delta": delta, "finish_reason": finish}],
        }

    return [
        chunk({"role": "assistant", "content": DELTAS[0]}),
        chunk({"content": DELTAS[1]}),
        chunk({}, "stop"),
    ]


# Responses text deltas, output items, and response.completed.
# https://developers.openai.com/api/reference/resources/responses/streaming-events
def responses_stream(model):
    response = {"id": "resp_matrix", "object": "response", "created_at": 1, "model": model}
    text = {"type": "output_text", "text": REPLY, "annotations": []}
    item = {
        "id": "msg_matrix", "type": "message", "role": "assistant",
        "status": "completed", "content": [text],
    }
    return [
        {"type": "response.created", "sequence_number": 0,
         "response": {**response, "status": "in_progress", "output": []}},
        *(
            {"type": "response.output_text.delta", "sequence_number": i,
             "item_id": "msg_matrix", "output_index": 0, "content_index": 0, "delta": delta}
            for i, delta in enumerate(DELTAS, 1)
        ),
        {"type": "response.completed", "sequence_number": 3,
         "response": {**response, "status": "completed", "output": [item],
                      "usage": {"input_tokens": 10, "output_tokens": 5, "total_tokens": 15}}},
    ]


# Messages content block flow and message_stop.
# https://platform.claude.com/docs/en/build-with-claude/streaming
def anthropic_stream(model):
    return [
        {"type": "message_start", "message": {
            "id": "msg_matrix", "model": model, "role": "assistant", "type": "message",
            "content": [], "stop_reason": None, "usage": {"input_tokens": 10, "output_tokens": 0},
        }},
        {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}},
        *(
            {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": delta}}
            for delta in DELTAS
        ),
        {"type": "content_block_stop", "index": 0},
        {"type": "message_delta", "delta": {"stop_reason": "end_turn"}, "usage": {"output_tokens": 5}},
        {"type": "message_stop"},
    ]


# streamGenerateContent, Candidate, Content, and finishReason.
# https://ai.google.dev/api/generate-content
def gemini_stream(_model):
    return [
        {"candidates": [{"index": 0, "content": {"role": "model", "parts": [{"text": DELTAS[0]}]}}]},
        {"candidates": [{
            "index": 0, "content": {"role": "model", "parts": [{"text": DELTAS[1]}]},
            "finishReason": "STOP",
        }], "usageMetadata": {"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15}},
    ]


def stream_fixture(protocol, model):
    cases = {"chat": chat_stream, "responses": responses_stream,
             "anthropic": anthropic_stream, "gemini": gemini_stream}
    return stream_wire(protocol, cases[protocol](model))


def stream_wire(protocol, events):
    wire = "".join(sse(event) for event in events)
    if protocol in ("chat", "responses"):
        wire += "data: [DONE]\n\n"
    return wire.encode()


TOOL_NAME = "get_weather"
TOOL_ID = "call_weather_fixture"
TOOL_ARGS = {"city": "Paris"}
TOOL_RESULT = '{"celsius":18}'
TOOL_SCHEMA = {
    "type": "object",
    "properties": {"city": {"type": "string"}},
    "required": ["city"],
    "additionalProperties": False,
}
TOOL_DESCRIPTION = "Get the temperature for a city"


# Function call history and corresponding outputs.
# https://developers.openai.com/api/docs/guides/function-calling
# https://platform.claude.com/docs/en/agents-and-tools/tool-use/handle-tool-calls
# https://ai.google.dev/gemini-api/docs/function-calling
def tool_fixture(protocol, model):
    arguments = json.dumps(TOOL_ARGS)
    if protocol == "chat":
        chunk = {"id": "chatcmpl-matrix", "object": "chat.completion.chunk", "created": 1, "model": model}
        events = [
            {**chunk, "choices": [{"index": 0, "delta": {"role": "assistant", "tool_calls": [{
                "index": 0, "type": "function", "id": TOOL_ID,
                "function": {"name": TOOL_NAME, "arguments": arguments},
            }]}, "finish_reason": None}]},
            {**chunk, "choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls"}]},
        ]
    elif protocol == "responses":
        response = {"id": "resp_matrix", "object": "response", "created_at": 1, "model": model}
        item = {"id": "fc_matrix", "call_id": TOOL_ID, "type": "function_call",
                "status": "completed", "name": TOOL_NAME, "arguments": arguments}
        events = [
            {"type": "response.created", "sequence_number": 0,
             "response": {**response, "status": "in_progress", "output": []}},
            {"type": "response.output_item.added", "sequence_number": 1, "output_index": 0,
             "item": {**item, "status": "in_progress", "arguments": ""}},
            {"type": "response.function_call_arguments.delta", "sequence_number": 2,
             "output_index": 0, "item_id": item["id"], "delta": arguments},
            {"type": "response.output_item.done", "sequence_number": 3, "output_index": 0, "item": item},
            {"type": "response.completed", "sequence_number": 4,
             "response": {**response, "status": "completed", "output": [item],
                          "usage": {"input_tokens": 10, "output_tokens": 5, "total_tokens": 15}}},
        ]
    elif protocol == "anthropic":
        start, *_ = anthropic_stream(model)
        events = [
            start,
            {"type": "content_block_start", "index": 0,
             "content_block": {"type": "tool_use", "id": TOOL_ID, "name": TOOL_NAME, "input": {}}},
            {"type": "content_block_delta", "index": 0,
             "delta": {"type": "input_json_delta", "partial_json": arguments}},
            {"type": "content_block_stop", "index": 0},
            {"type": "message_delta", "delta": {"stop_reason": "tool_use"}, "usage": {"output_tokens": 5}},
            {"type": "message_stop"},
        ]
    elif protocol == "gemini":
        events = [{"candidates": [{"index": 0, "content": {"role": "model", "parts": [{
            "functionCall": {"id": TOOL_ID, "name": TOOL_NAME, "args": TOOL_ARGS},
        }]}, "finishReason": "STOP"}],
            "usageMetadata": {"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15}}]
    else:
        raise ValueError(f"unknown backend: {protocol}")
    return stream_wire(protocol, events)


# Models endpoint response shapes, used by the real registry startup.
# https://developers.openai.com/api/reference/resources/models/methods/list
# https://platform.claude.com/docs/en/api/models/list
# https://ai.google.dev/api/models#method:-models.list
def model_inventory(protocol, models):
    if protocol == "gemini":
        return "/v1beta/models", {"models": [{"name": f"models/{model}", "displayName": model} for model in models]}
    if protocol == "anthropic":
        return "/v1/models", {
            "data": [
                {"id": model, "type": "model", "display_name": model, "created_at": "2024-10-22T00:00:00Z"}
                for model in models
            ],
            "has_more": False, "first_id": models[0], "last_id": models[-1],
        }
    return "/v1/models", {"object": "list", "data": [
        {"id": model, "object": "model", "created": 1, "owned_by": "fixture"} for model in models
    ]}


CUSTOM_NAME = "apply_patch"
CUSTOM_CALL_ID = "call_patch_fixture"
CUSTOM_ITEM_ID = "ctc_matrix_native"
CUSTOM_INPUT_PARTS = ("*** Begin Patch\n", "*** End Patch\n")
CUSTOM_INPUT = "".join(CUSTOM_INPUT_PARTS)
CUSTOM_RESULT = "Patch result: \"accepted\"\n"
CUSTOM_FORMAT = {
    "type": "grammar", "syntax": "lark",
    "definition": r'start: "*** Begin Patch" "\n" "*** End Patch" "\n"',
}


# Responses custom tool item and custom_tool_call_input delta/done.
# https://developers.openai.com/api/reference/resources/responses/streaming-events
# Chat function call chunks used by the approved one-string projection.
# https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
def custom_tool_fixture(protocol, model):
    if protocol == "chat":
        chunk = {"id": "chatcmpl-matrix-custom", "object": "chat.completion.chunk", "created": 1, "model": model}

        def event(delta, finish=None):
            return {**chunk, "choices": [{"index": 0, "delta": delta, "finish_reason": finish}]}

        args = json.dumps({"input": CUSTOM_INPUT})
        return stream_wire(protocol, [
            event({"role": "assistant", "tool_calls": [{
                "index": 0, "type": "function", "id": CUSTOM_CALL_ID,
                "function": {"name": CUSTOM_NAME, "arguments": args[:15]},
            }]}),
            event({"tool_calls": [{"index": 0, "function": {"arguments": args[15:]}}]}),
            event({}, "tool_calls"),
        ])
    response = {"id": "resp_matrix_custom", "object": "response", "created_at": 1, "model": model}
    item = {"id": CUSTOM_ITEM_ID, "type": "custom_tool_call", "status": "completed",
            "call_id": CUSTOM_CALL_ID, "name": CUSTOM_NAME, "input": CUSTOM_INPUT}
    return stream_wire(protocol, [
        {"type": "response.created", "sequence_number": 0,
         "response": {**response, "status": "in_progress", "output": []}},
        {"type": "response.output_item.added", "sequence_number": 1, "output_index": 0,
         "item": {**item, "status": "in_progress", "input": ""}},
        *({"type": "response.custom_tool_call_input.delta", "sequence_number": i,
           "output_index": 0, "item_id": CUSTOM_ITEM_ID, "delta": delta}
          for i, delta in enumerate(CUSTOM_INPUT_PARTS, 2)),
        {"type": "response.custom_tool_call_input.done", "sequence_number": 4,
         "output_index": 0, "item_id": CUSTOM_ITEM_ID, "input": CUSTOM_INPUT},
        {"type": "response.output_item.done", "sequence_number": 5, "output_index": 0, "item": item},
        {"type": "response.completed", "sequence_number": 6,
         "response": {**response, "status": "completed", "output": [item],
                      "usage": {"input_tokens": 10, "output_tokens": 5, "total_tokens": 15}}},
    ])
