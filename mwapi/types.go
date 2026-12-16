package mwapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
)

type TokenType string

const (
	TokenCSRF  TokenType = "csrf"
	TokenLogin TokenType = "login"
)

type MWError struct {
	Code string `json:"code"`
	Info string `json:"info,omitempty"`
	Text string `json:"text,omitempty"`
}

type MWWarning struct {
	MWError
	Module string `json:"module,omitempty"`
}

type Envelope struct {
	// WarningList holds non-legacy warning arrays. Warnings retains the old
	// module-keyed object for API calls using the legacy error format.
	WarningList []MWWarning       `json:"-"`
	Error       *MWError          `json:"error,omitempty"`
	Errors      []MWError         `json:"errors,omitempty"`
	Warnings    map[string]any    `json:"warnings,omitempty"`
	Continue    map[string]string `json:"continue,omitempty"`
}

// decodeEnvelope accepts both Action API warning shapes and converts numeric
// continuation values to request-ready strings without losing precision.
func decodeEnvelope(data []byte, dst *Envelope) error {
	type envelopeAlias Envelope
	var wire struct {
		envelopeAlias
		Warnings json.RawMessage            `json:"warnings"`
		Continue map[string]json.RawMessage `json:"continue"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	// Keep API errors even when optional metadata has an unfamiliar shape.
	*dst = Envelope(wire.envelopeAlias)
	if raw := bytes.TrimSpace(wire.Warnings); len(raw) > 0 {
		if raw[0] == '[' {
			if err := json.Unmarshal(raw, &dst.WarningList); err != nil {
				return err
			}
		} else if err := json.Unmarshal(raw, &dst.Warnings); err != nil {
			return err
		}
	}
	if wire.Continue != nil {
		dst.Continue = make(map[string]string, len(wire.Continue))
		for key, raw := range wire.Continue {
			var value string
			if len(raw) > 0 && raw[0] == '"' {
				if err := json.Unmarshal(raw, &value); err != nil {
					return err
				}
			} else {
				var num json.Number
				if err := json.Unmarshal(raw, &num); err != nil {
					return fmt.Errorf("invalid continuation %q: %w", key, err)
				}
				if num == "" {
					return fmt.Errorf("invalid continuation %q", key)
				}
				value = num.String()
			}
			dst.Continue[key] = value
		}
	}
	return nil
}

type Response struct {
	StatusCode int
	Header     http.Header
	Envelope

	Raw json.RawMessage
}

func (r *Response) Into(out any) error {
	return json.Unmarshal(r.Raw, out)
}
