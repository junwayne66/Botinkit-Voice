package intent

import (
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"
)

const (
	maxJSONDepth = 10
	maxSegments  = 16
	maxActItems  = 8
	maxSlots     = 48
)

func decode(body string, input IntentInput, spoken transcript) (IntentFrame, error) {
	if len(body) > maxPayloadBytes || !utf8.ValidString(body) {
		return IntentFrame{}, ErrInvalidOutput
	}
	var header struct{ Kind string }
	if err := json.Unmarshal([]byte(body), &header); err != nil {
		return IntentFrame{}, ErrInvalidOutput
	}
	switch header.Kind {
	case "IntentFrame":
		var frame IntentFrame
		if !decodeObject(body, &frame) || !validateFrame(&frame, input, spoken) {
			return IntentFrame{}, ErrInvalidOutput
		}
		return frame, nil
	case "ParseFailure":
		var failure struct {
			Kind   string       `json:"kind"`
			Reason ParseFailure `json:"reason"`
		}
		if decodeObject(body, &failure) {
			switch failure.Reason {
			case ErrTimeout, ErrCanceled, ErrNotPermitted, ErrUnavailable, ErrInvalidOutput:
				return IntentFrame{}, failure.Reason
			}
		}
	}
	return IntentFrame{}, ErrInvalidOutput
}

// The token pass enforces exact field names, required fields, fixed array
// lengths and unique keys before encoding/json populates the C03 types.
func decodeObject(body string, dst any) bool {
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	if !readValue(dec, reflect.TypeOf(dst).Elem(), false, 0) {
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		return false
	}
	return json.Unmarshal([]byte(body), dst) == nil
}

func readValue(dec *json.Decoder, typ reflect.Type, optional bool, depth int) bool {
	if depth > maxJSONDepth {
		return false
	}
	token, err := dec.Token()
	if err != nil {
		return false
	}
	if token == nil {
		// The required nullable C03 field is Slot.Value.
		return !optional && typ.Kind() == reflect.Pointer
	}
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.Struct:
		return token == json.Delim('{') && readFields(dec, typ, depth)
	case reflect.Array, reflect.Slice:
		if token != json.Delim('[') {
			return false
		}
		n := 0
		for dec.More() {
			n++
			if n > maxSegments || !readValue(dec, typ.Elem(), false, depth+1) {
				return false
			}
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim(']') && (typ.Kind() != reflect.Array || n == typ.Len())
	default:
		_, delimiter := token.(json.Delim)
		return !delimiter
	}
}

func readFields(dec *json.Decoder, typ reflect.Type, depth int) bool {
	type field struct {
		typ      reflect.Type
		optional bool
	}
	fields := make(map[string]field, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		name, option, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name != "-" {
			fields[name] = field{typ: f.Type, optional: option == "omitempty"}
		}
	}
	for dec.More() {
		token, err := dec.Token()
		name, isName := token.(string)
		f, known := fields[name]
		if err != nil || !isName || !known || !readValue(dec, f.typ, f.optional, depth+1) {
			return false
		}
		delete(fields, name)
	}
	end, err := dec.Token()
	if err != nil || end != json.Delim('}') {
		return false
	}
	for _, f := range fields {
		if !f.optional {
			return false
		}
	}
	return true
}
