package aipapi

import (
	"errors"
	"unicode/utf8"
)

// ValidateCustomArgumentJSON checks the optional original custom argument
// document without treating it as an independent argument value.
func (tc ToolCallItem) ValidateCustomArgumentJSON() error {
	if tc.CustomArgumentJSON == "" {
		return nil
	}
	if !tc.CustomTool {
		return errors.New("original argument JSON requires a custom tool")
	}
	if len(tc.CustomArgumentJSON) > MaxPartJSONBytes {
		return errors.New("original argument JSON exceeds content limit")
	}
	if !utf8.ValidString(tc.CustomArgumentJSON) {
		return errors.New("original argument JSON must be valid UTF-8")
	}
	raw := []byte(tc.CustomArgumentJSON)
	if !validCustomToolJSON(raw, `"`) {
		return errors.New("original argument JSON must be one JSON string")
	}
	text, err := decodeCustomArgumentText(raw)
	if err != nil {
		return errors.New("original argument JSON must be one JSON string")
	}
	if len(text) > MaxToolParametersBytes {
		return errors.New("original argument JSON decoded text exceeds tool parameters limit")
	}
	if text != tc.Arguments {
		return errors.New("original argument JSON disagrees with arguments")
	}
	return nil
}
