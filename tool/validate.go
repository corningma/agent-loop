package tool

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ValidationError lists every problem found in one payload, so the model gets
// one actionable message instead of discovering issues one at a time.
type ValidationError struct {
	Issues []string
}

func (e *ValidationError) Error() string {
	return "invalid arguments:\n  - " + strings.Join(e.Issues, "\n  - ")
}

// DecodeArgs decodes raw JSON into the struct type and enforces the `desc`/
// `enum`/`min`/`max`/`minlen`/`maxlen`/`pattern` struct tags.
//
// Unknown fields are rejected: a model that invents a parameter should be told,
// not silently truncated.
func DecodeArgs[T any](raw map[string]any) (T, error) {
	var zero, out T
	if raw == nil {
		raw = map[string]any{}
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return zero, &ValidationError{Issues: []string{"<root>: arguments are not JSON-serialisable"}}
	}

	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return zero, &ValidationError{Issues: []string{friendlyDecodeError(err, raw)}}
	}

	if issues := validateStruct(reflect.ValueOf(out)); len(issues) > 0 {
		return zero, &ValidationError{Issues: issues}
	}
	return out, nil
}

func friendlyDecodeError(err error, raw map[string]any) string {
	var typeErr *json.UnmarshalTypeError
	if ok := asTypeError(err, &typeErr); ok {
		field := typeErr.Field
		if field == "" {
			field = "<root>"
		}
		return fmt.Sprintf("%s: expected %s, got %s", field, typeErr.Type, typeErr.Value)
	}
	msg := err.Error()
	if strings.Contains(msg, "unknown field") {
		known := make([]string, 0, len(raw))
		for k := range raw {
			known = append(known, k)
		}
		return fmt.Sprintf("%s (supplied keys: %v)", msg, known)
	}
	return msg
}

func asTypeError(err error, target **json.UnmarshalTypeError) bool {
	if te, ok := err.(*json.UnmarshalTypeError); ok {
		*target = te
		return true
	}
	return false
}

// validateStruct walks exported fields and checks declarative constraints.
func validateStruct(v reflect.Value) []string {
	var issues []string
	walkFields(v, "", &issues)
	return issues
}

func walkFields(v reflect.Value, prefix string, issues *[]string) {
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return
	}
	t := v.Type()

	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, opts := parseJSONTag(f)
		if name == "-" {
			continue
		}
		if name == "" {
			name = toSnake(f.Name)
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		if opts.squash {
			walkFields(v.Field(i), prefix, issues)
			continue
		}
		checkField(f, v.Field(i), path, opts.omitempty, issues)
	}
}

func checkField(f reflect.StructField, val reflect.Value, path string, optional bool, issues *[]string) {
	for val.Kind() == reflect.Ptr {
		if val.IsNil() {
			return
		}
		val = val.Elem()
	}

	// An optional (omitempty) field left at its zero value was simply not
	// supplied by the caller, so range/length/enum constraints must not apply.
	// Without this every `min:"1"` on an optional int rejects an omitted field.
	if optional && val.IsZero() {
		return
	}

	// enum from tag
	if raw := f.Tag.Get("enum"); raw != "" && val.Kind() == reflect.String {
		allowed := strings.Split(raw, ",")
		found := false
		for _, a := range allowed {
			if strings.TrimSpace(a) == val.String() {
				found = true
				break
			}
		}
		if !found {
			*issues = append(*issues, fmt.Sprintf("%s: %q is not one of [%s]", path, val.String(), strings.Join(allowed, ", ")))
		}
	}

	switch val.Kind() {
	case reflect.String:
		s := val.String()
		if raw := f.Tag.Get("minlen"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && len([]rune(s)) < n {
				*issues = append(*issues, fmt.Sprintf("%s: length %d is below minlen %d", path, len([]rune(s)), n))
			}
		}
		if raw := f.Tag.Get("maxlen"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && len([]rune(s)) > n {
				*issues = append(*issues, fmt.Sprintf("%s: length %d exceeds maxlen %d", path, len([]rune(s)), n))
			}
		}
		if raw := f.Tag.Get("pattern"); raw != "" {
			if re, err := regexp.Compile(raw); err == nil && !re.MatchString(s) {
				*issues = append(*issues, fmt.Sprintf("%s: %q does not match %s", path, s, raw))
			}
		}
		if raw := f.Tag.Get("format"); raw != "" && s != "" {
			if msg := checkFormat(raw, s); msg != "" {
				*issues = append(*issues, path+": "+msg)
			}
		}

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n := float64(val.Int())
		checkRange(f, n, path, issues)

	case reflect.Float32, reflect.Float64:
		checkRange(f, val.Float(), path, issues)

	case reflect.Slice, reflect.Array:
		if raw := f.Tag.Get("minlen"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && val.Len() < n {
				*issues = append(*issues, fmt.Sprintf("%s: has %d items, needs at least %d", path, val.Len(), n))
			}
		}
		if raw := f.Tag.Get("maxlen"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && val.Len() > n {
				*issues = append(*issues, fmt.Sprintf("%s: has %d items, max is %d", path, val.Len(), n))
			}
		}
		for i := 0; i < val.Len(); i++ {
			walkFields(val.Index(i), fmt.Sprintf("%s[%d]", path, i), issues)
		}

	case reflect.Struct:
		walkFields(val, path, issues)
	}
}

func checkRange(f reflect.StructField, n float64, path string, issues *[]string) {
	if raw := f.Tag.Get("min"); raw != "" {
		if min, err := strconv.ParseFloat(raw, 64); err == nil && n < min {
			*issues = append(*issues, fmt.Sprintf("%s: %s is below minimum %s", path, num(n), raw))
		}
	}
	if raw := f.Tag.Get("max"); raw != "" {
		if max, err := strconv.ParseFloat(raw, 64); err == nil && n > max {
			*issues = append(*issues, fmt.Sprintf("%s: %s exceeds maximum %s", path, num(n), raw))
		}
	}
}

func num(n float64) string {
	if n == math.Trunc(n) {
		return strconv.FormatInt(int64(n), 10)
	}
	return strconv.FormatFloat(n, 'f', -1, 64)
}

func checkFormat(format, s string) string {
	switch format {
	case "email":
		if !strings.Contains(s, "@") || strings.HasPrefix(s, "@") || strings.HasSuffix(s, "@") {
			return fmt.Sprintf("%q is not a valid email", s)
		}
	case "url":
		if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
			return fmt.Sprintf("%q must start with http:// or https://", s)
		}
	case "date":
		if _, err := time.Parse("2006-01-02", s); err != nil {
			return fmt.Sprintf("%q must be a date in YYYY-MM-DD form", s)
		}
	}
	return ""
}
