package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type tokenUsage struct {
	Input  int64 `json:"input_tokens"`
	Output int64 `json:"output_tokens"`
	Read   int64 `json:"cache_read_input_tokens"`
	Write  int64 `json:"cache_creation_input_tokens"`
}

type messageOutput struct {
	w                                     http.ResponseWriter
	stream, started, openAI, includeUsage bool
	id, session, model, fresh             string
	created                               int64
	usage                                 tokenUsage
	text                                  strings.Builder
}

func (o *messageOutput) identify(id string) {
	o.session = id
	prefix := "msg_"
	if o.openAI {
		prefix = "chatcmpl-"
	}
	o.id = prefix + randomHex(12)
	o.w.Header().Set("X-Request-Id", o.id)
	o.w.Header().Set("X-Session-Id", id)
	o.w.Header().Set("Cache-Control", "no-store, no-transform")
}

func (o *messageOutput) fail(code int, msg string) {
	kind := map[int]string{400: "invalid_request_error", 401: "authentication_error", 404: "not_found_error", 409: "conflict_error"}[code]
	detail := object{"type": orDefault(kind, "api_error"), "message": msg}
	body := object{"error": detail}
	if o.openAI {
		detail["code"] = code
	} else {
		body["type"] = "error"
	}
	if o.started {
		o.event("error", body)
		return
	}
	if o.session != "" {
		body["session_id"] = o.session
		body["id"] = o.id
	}
	if o.fresh != "" && !o.stream {
		body["session_key"] = o.fresh
	}
	reply(o.w, code, body)
}

func (o *messageOutput) event(name string, data object) error {
	data["session_id"], data["id"] = o.session, o.id
	prefix := ""
	if !o.openAI {
		data["type"] = name
		prefix = "event: " + name + "\n"
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(o.w, "%sdata: %s\n\n", prefix, raw); err != nil {
		return err
	}
	return http.NewResponseController(o.w).Flush()
}

func (o *messageOutput) message() object {
	return object{"type": "message", "id": o.id, "session_id": o.session, "model": o.model, "role": "assistant",
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": o.usage}
}

func (o *messageOutput) start() error {
	o.started = true
	o.w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	o.w.Header().Set("X-Accel-Buffering", "no")
	if o.openAI {
		return o.event("", o.chunk(object{"role": "assistant", "content": ""}, nil))
	}
	if err := o.event("message_start", object{"message": o.message()}); err != nil {
		return err
	}
	return o.event("content_block_start", object{"index": 0, "content_block": object{"type": "text", "text": ""}})
}

func (o *messageOutput) delta(text string) error {
	o.text.WriteString(text)
	if !o.stream {
		return nil
	}
	if !o.started {
		if err := o.start(); err != nil {
			return err
		}
	}
	if o.openAI {
		return o.event("", o.chunk(object{"content": text}, nil))
	}
	return o.event("content_block_delta", object{"index": 0, "delta": object{"type": "text_delta", "text": text}})
}

func (o *messageOutput) finish(reason string) error {
	if o.stream && !o.started {
		if err := o.start(); err != nil {
			return err
		}
	}
	if o.openAI {
		return o.finishOpenAI(reason)
	}
	if !o.stream {
		msg := o.message()
		msg["content"] = []object{{"type": "text", "text": o.text.String()}}
		msg["stop_reason"] = reason
		if o.fresh != "" {
			msg["session_key"] = o.fresh
		}
		reply(o.w, 200, msg)
		return nil
	}
	if err := o.event("content_block_stop", object{"index": 0}); err != nil {
		return err
	}
	if err := o.event("message_delta", object{"delta": object{"stop_reason": reason, "stop_sequence": nil}, "usage": o.usage}); err != nil {
		return err
	}
	return o.event("message_stop", object{})
}

func (o *messageOutput) chunk(delta object, reason any) object {
	return object{"object": "chat.completion.chunk", "created": o.created, "model": o.model,
		"choices": []object{{"index": 0, "delta": delta, "finish_reason": reason}}}
}

func (o *messageOutput) finishOpenAI(reason string) error {
	stop := "stop"
	if reason == "max_tokens" {
		stop = "length"
	}
	input := o.usage.Input + o.usage.Read + o.usage.Write
	usage := object{"prompt_tokens": input, "completion_tokens": o.usage.Output, "total_tokens": input + o.usage.Output,
		"prompt_tokens_details": object{"cached_tokens": o.usage.Read}}
	if !o.stream {
		msg := object{"object": "chat.completion", "id": o.id, "session_id": o.session, "created": o.created, "model": o.model, "usage": usage,
			"choices": []object{{"index": 0, "message": object{"role": "assistant", "content": o.text.String()}, "finish_reason": stop}}}
		if o.fresh != "" {
			msg["session_key"] = o.fresh
		}
		reply(o.w, 200, msg)
		return nil
	}
	if err := o.event("", o.chunk(object{}, stop)); err != nil {
		return err
	}
	if o.includeUsage {
		msg := o.chunk(nil, nil)
		msg["choices"], msg["usage"] = []object{}, usage
		if err := o.event("", msg); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(o.w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	return http.NewResponseController(o.w).Flush()
}
