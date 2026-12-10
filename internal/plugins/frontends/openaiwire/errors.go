package openaiwire

import (
	"net/http"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type APIError struct {
	Error struct {
		Message string  `json:"message"`
		Type    string  `json:"type"`
		Param   any     `json:"param"`
		Code    *string `json:"code,omitempty"`
	} `json:"error"`
}

// WriteErrorJSON writes an OpenAI-shaped JSON error before any streamed bytes.
func WriteErrorJSON(w http.ResponseWriter, status int, message, errType, code string) error {
	return WriteParamErrorJSON(w, status, message, errType, code, "")
}

// WriteParamErrorJSON reports an invalid request control in the OpenAI error envelope.
func WriteParamErrorJSON(w http.ResponseWriter, status int, message, errType, code, param string) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	var we APIError
	we.Error.Message = message
	we.Error.Type = errType
	if param != "" {
		we.Error.Param = param
	}
	if code != "" {
		we.Error.Code = &code
	}
	return jsoncodec.NewEncoder(w).Encode(we)
}
