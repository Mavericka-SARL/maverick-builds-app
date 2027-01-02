package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// A developer's write refuses a field it does not take (found
// 2026-12-22): "parent_code" sent for "parent_member_id" was dropped without a
// word, and the member was made without its parent. The refusal names the
// field, so a person, a script or the AI Developer sees the misspelling at
// once instead of a model that differs from what it asked for.

// unknownFieldError names a field a write does not take.
type unknownFieldError string

func (e unknownFieldError) Error() string {
	return fmt.Sprintf("unknown field %q: this request does not take it (check its spelling)", string(e))
}

// knownFieldsErr turns the decoder's unknown-field error into one naming
// the field; any other error is as it was.
func knownFieldsErr(err error) error {
	if err == nil {
		return nil
	}
	if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return unknownFieldError(strings.Trim(field, `"`))
	}
	return err
}

// decodeKnownFields decodes r's JSON body into v, refusing a field v does
// not have. Each refusal is logged with its route, so whoever runs the
// server sees which client sends a field a write does not take.
func (h *handler) decodeKnownFields(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := knownFieldsErr(dec.Decode(v))
	var u unknownFieldError
	if errors.As(err, &u) {
		h.log.Info().Str("method", r.Method).Str("path", r.URL.Path).Str("field", string(u)).
			Msg("a write was refused: it sent a field it does not take")
	}
	return err
}

// unknownFieldOr is err when it names a field the write does not take, else
// fallback: a handler's own message for a body it cannot read stays as it was.
func unknownFieldOr(err, fallback error) error {
	var u unknownFieldError
	if errors.As(err, &u) {
		return u
	}
	return fallback
}

// isUnknownField reports whether err names a field the write does not take.
func isUnknownField(err error) bool {
	var u unknownFieldError
	return errors.As(err, &u)
}
