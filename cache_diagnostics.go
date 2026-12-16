package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Counts refer only to this request's input, not to history held upstream.
// A reset is an observed full resend on the same socket, not a cache verdict.
type cacheDiagnostics struct {
	Images         int    `json:"images"`
	FirstImageItem int    `json:"first_image_item,omitempty"`
	Chained        bool   `json:"chained"`
	Reset          bool   `json:"reset,omitempty"`
	Prefix         string `json:"prefix,omitempty"`
}

// A restart deliberately breaks comparability. A log reader cannot test guesses
// about prompts against persisted hashes without this process-local key.
var cacheLogKey = func() [32]byte {
	var key [32]byte
	rand.Read(key[:])
	return key
}()

func measureCache(body map[string]any, scope string) *cacheDiagnostics {
	d := &cacheDiagnostics{Chained: stringField(body, "previous_response_id") != ""}
	input, _ := body["input"].([]any)
	for i, raw := range input {
		item, _ := raw.(map[string]any)
		before := d.Images
		d.Images += inputImages(item)
		if before == 0 && d.Images > 0 {
			d.FirstImageItem = i + 1
		}
	}
	// Hash only the request head, not the growing history. Delta input is not
	// the start of a conversation and must not affect this fingerprint.
	mac := hmac.New(sha256.New, cacheLogKey[:])
	enc := json.NewEncoder(mac)
	for _, part := range []any{scope, body["model"], body["instructions"], body["tools"], body["reasoning"], body["tool_choice"], body["text"]} {
		if err := enc.Encode(part); err != nil {
			return d
		}
	}
	d.Prefix = hex.EncodeToString(mac.Sum(nil)[:12])
	return d
}

// Walk only Responses image locations. Tool arguments and user JSON that
// happen to describe an image are not images on the wire.
func inputImages(item map[string]any) int {
	switch stringField(item, "type") {
	case "input_image":
		return 1
	case "computer_call_output":
		output, _ := item["output"].(map[string]any)
		if stringField(output, "type") == "computer_screenshot" {
			return 1
		}
	}
	count := 0
	for _, field := range []string{"content", "output"} {
		parts, _ := item[field].([]any)
		for _, raw := range parts {
			part, _ := raw.(map[string]any)
			if stringField(part, "type") == "input_image" {
				count++
			}
		}
	}
	return count
}
