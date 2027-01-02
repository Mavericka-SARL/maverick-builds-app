package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
)

// plainDecodeError says in words what a request's JSON body got wrong, when
// err's chain holds an error of the JSON decoder; ok is false for any other
// error. The field is named as the request spells it.
func plainDecodeError(err error) (msg string, ok bool) {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		want, got := jsonTypeWords(te.Type), jsonValueWords(te.Value)
		if te.Field == "" {
			return fmt.Sprintf("the request could not be read: it must be %s, not %s", want, got), true
		}
		return fmt.Sprintf("the request could not be read: %q must be %s, not %s", te.Field, want, got), true
	}
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return fmt.Sprintf("the request could not be read: it is not valid JSON (at character %d)", se.Offset), true
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return "the request could not be read: it ends too soon", true
	}
	if errors.Is(err, io.EOF) {
		return "the request could not be read: it is empty", true
	}
	return "", false
}

// jsonTypeWords names what a Go type takes from JSON.
func jsonTypeWords(t reflect.Type) string {
	if t == nil {
		return "something else"
	}
	switch t.Kind() {
	case reflect.Pointer:
		return jsonTypeWords(t.Elem())
	case reflect.Bool:
		return "true or false"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "a whole number"
	case reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.String:
		return "text"
	case reflect.Slice, reflect.Array:
		return "a list"
	case reflect.Map, reflect.Struct:
		return "an object"
	default:
		return "something else"
	}
}

// jsonValueWords names the JSON value the decoder found ("string",
// "number -5", "array", …).
func jsonValueWords(v string) string {
	switch {
	case v == "string":
		return "text"
	case strings.HasPrefix(v, "number"):
		return "a number"
	case v == "bool":
		return "true or false"
	case v == "array":
		return "a list"
	case v == "object":
		return "an object"
	case v == "null":
		return "empty"
	}
	return "something else"
}
