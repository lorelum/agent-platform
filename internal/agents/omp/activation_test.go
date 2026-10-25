package omp

import (
	"encoding/json"
	"testing"
)

func activationJSON(configSHA, modelsSHA string, file, discovery string, dirs, sessions string) json.RawMessage {
	return json.RawMessage(`{"configSHA256":"` + configSHA + `","modelsSHA256":"` + modelsSHA + `","file":{"status":"` + file + `"},"discovery":{"status":"` + discovery + `"},"directories":` + dirs + `,"sessions":` + sessions + `}`)
}

func TestActivationStatusDistinguishesNoMatchPartialAndUnknown(t *testing.T) {
	const configSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const modelsSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	noMatch, err := decodeActivation(activationJSON(configSHA, modelsSHA, "succeeded", "succeeded", "[]", "[]"), configSHA, modelsSHA)
	if err != nil || noMatch.Status() != "activated" {
		t.Fatalf("no match: %v %v", noMatch, err)
	}
	partial, err := decodeActivation(activationJSON(configSHA, modelsSHA, "succeeded", "succeeded",
		`[{"cwd":"/workspace","status":"succeeded"}]`,
		`[{"agentId":"a","cwd":"/workspace","status":"succeeded"},{"agentId":"b","cwd":"/workspace","status":"failed","reason":"no rollout"}]`), configSHA, modelsSHA)
	if err != nil || partial.Status() != "partial" {
		t.Fatalf("partial: %v %v", partial, err)
	}
	unknown, err := decodeActivation(activationJSON(configSHA, modelsSHA, "unknown", "succeeded", "[]", "[]"), configSHA, modelsSHA)
	if err != nil || unknown.Status() != "unknown" {
		t.Fatalf("unknown: %v %v", unknown, err)
	}
	if _, err := decodeActivation(activationJSON(configSHA, modelsSHA, "succeeded", "succeeded", `[]`, `[]`), modelsSHA, configSHA); err == nil {
		t.Fatal("hash mismatch admitted")
	}
	if _, err := decodeActivation(activationJSON(configSHA, modelsSHA, "succeeded", "succeeded",
		`[{"cwd":"/workspace","status":"failed"}]`,
		`[{"agentId":"a","cwd":"/workspace","status":"succeeded"}]`), configSHA, modelsSHA); err == nil {
		t.Fatal("session success without directory evidence admitted")
	}
}
