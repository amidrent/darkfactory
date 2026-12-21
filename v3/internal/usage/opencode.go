package usage

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"math/big"
	"strconv"
	"strings"
)

const (
	OpenCodeVersion                = "2.6.3"
	OpenCodeAssistant NativeFormat = "Session.Message.Assistant"
)

// OpenCode 2.6.3: Session.Message.Assistant belongs to a session outside
// the message (session_message.session_id). Its TokenUsage.Info contains
// non-cached input, visible output and three separate cache/reasoning terms.
// Never also count session.step.ended, parts, session roll-ups or Pi messages.
func decodeOpenCode(b NativeBinding, f NativeFrame) (nativeCompletion, error) {
	// Other message and step types can have incompatible field shapes. Do
	// not interpret their payloads using the assistant accounting schema.
	var header struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(f.Data, &header); err != nil {
		return nativeCompletion{}, ErrMalformed
	}
	if header.Type != "assistant" {
		return nativeCompletion{}, nil
	}
	var message struct {
		ID      string  `json:"id"`
		Session *string `json:"sessionID"`
		Model   struct {
			ID       string `json:"id"`
			Provider string `json:"providerID"`
		} `json:"model"`
		Time struct {
			Created   int64  `json:"created"`
			Completed *int64 `json:"completed"`
		} `json:"time"`
		Finish string `json:"finish"`
		Tokens *struct {
			Input     *int64 `json:"input"`
			Output    *int64 `json:"output"`
			Reasoning *int64 `json:"reasoning"`
			Cache     struct {
				Read  *int64 `json:"read"`
				Write *int64 `json:"write"`
			} `json:"cache"`
		} `json:"tokens"`
		Cost jsontext.Value `json:"cost"`
	}
	if err := json.Unmarshal(f.Data, &message); err != nil {
		return nativeCompletion{}, ErrMalformed
	}
	if message.Time.Completed == nil {
		return nativeCompletion{}, nil
	}
	switch message.Finish {
	case "stop", "length", "tool-calls", "content-filter":
	default:
		return nativeCompletion{}, nil
	}
	if !strings.HasPrefix(message.ID, "msg_") || len(message.ID) == len("msg_") {
		return nativeCompletion{}, ErrMalformed
	}
	if err := validateIdentifier("message ID", message.ID, maxIdentifierLen); err != nil {
		return nativeCompletion{}, err
	}
	completed := *message.Time.Completed
	if message.Session != nil && *message.Session != b.Scope.Session ||
		message.Model.ID != b.Scope.Model || message.Model.Provider != b.Provider ||
		message.Time.Created < b.Scope.StartMS || completed < message.Time.Created || completed > f.AtMS {
		return nativeCompletion{}, ErrScope
	}
	// The installed exporter can put either provider USD or a locally
	// calculated estimate in cost, without the source discriminator. Validate
	// the number but never promote it (including subscription zero) to a bill.
	if len(message.Cost) != 0 {
		if err := validateOpenCodeCost(message.Cost); err != nil {
			return nativeCompletion{}, err
		}
	}
	c := nativeCompletion{id: message.ID, atMS: completed}
	if t := message.Tokens; t != nil {
		if t.Reasoning == nil {
			return nativeCompletion{}, ErrIncomplete
		}
		var err error
		c.tokens, err = exclusiveNativeTokens(t.Input, t.Output, t.Cache.Read, t.Cache.Write, *t.Reasoning)
		if err != nil {
			return nativeCompletion{}, err
		}
	}
	return c, nil
}

// OpenCode serializes JS numbers, unlike the decimal-only billing contract.
// Bound the exponent before constructing a rational, then check the same
// exact micro-USD overflow boundary as a decimal without using float64.
func validateOpenCodeCost(raw jsontext.Value) error {
	if len(raw) > 64 || raw.Kind() != '0' || raw[0] == '-' || !raw.IsValid() {
		return ErrMalformed
	}
	s := string(raw)
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exp, err := strconv.Atoi(s[i+1:])
		if err != nil || exp < -324 || exp > 308 {
			return ErrOverflow
		}
	}
	amount, ok := new(big.Rat).SetString(s)
	if !ok {
		return ErrMalformed
	}
	_, err := (USD{rat: amount}).MicroUSD()
	return err
}
