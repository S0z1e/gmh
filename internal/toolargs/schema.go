// Package toolargs validates the JSON-schema subset used by harness tools.
// Unsupported assertions are errors, never silently unenforced constraints.
package toolargs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	typeObject uint8 = 1 << iota
	typeArray
	typeString
	typeInteger
	typeNumber
	typeBoolean
	typeNull
)

type compiledSchema struct {
	isBool      bool
	boolVal     bool
	hasType     bool
	typeMask    uint8
	typeDesc    any
	enum        []any
	hasConst    bool
	constVal    any
	allOf       []*compiledSchema
	anyOf       []*compiledSchema
	oneOf       []*compiledSchema
	not         *compiledSchema
	required    []string
	properties  map[string]*compiledSchema
	addlProps   *compiledSchema
	items       *compiledSchema
	minItems    *big.Rat
	maxItems    *big.Rat
	minLength   *big.Rat
	maxLength   *big.Rat
	pattern     *regexp.Regexp
	minimum     *big.Rat
	maximum     *big.Rat
	exclMinimum *big.Rat
	exclMaximum *big.Rat
}

type cachedSchema struct {
	compiled *compiledSchema
	err      error
}

var (
	schemaCacheMu sync.RWMutex
	schemaCache   = map[string]cachedSchema{}
)

const maxSchemaCacheEntries = 1024

func compileCached(raw json.RawMessage) (*compiledSchema, error) {
	schemaCacheMu.RLock()
	entry, ok := schemaCache[string(raw)]
	schemaCacheMu.RUnlock()
	if ok {
		return entry.compiled, entry.err
	}
	var schema any
	if err := decodeJSON(raw, &schema); err != nil {
		err = fmt.Errorf("invalid schema: %w", err)
		return nil, err
	}
	cs, err := compileSchema(schema, 0)
	if err == nil {
		key := string(raw)
		schemaCacheMu.Lock()
		if len(schemaCache) >= maxSchemaCacheEntries {
			clear(schemaCache)
		}
		schemaCache[key] = cachedSchema{compiled: cs}
		schemaCacheMu.Unlock()
	}
	return cs, err
}

// Schema checks the supported subset: types, object properties/required,
// additionalProperties, array items and bounds, string bounds/pattern, numeric
// bounds, enum/const, and allOf/anyOf/oneOf/not. Local/remote references and other
// assertions are deliberately rejected. Metadata keywords have no assertions.
func Schema(raw json.RawMessage) error {
	_, err := compileCached(raw)
	return err
}

func Validate(raw json.RawMessage, args string) error {
	cs, err := compileCached(raw)
	if err != nil {
		return err
	}
	var value any
	if err := decodeJSONString(args, &value); err != nil {
		return fmt.Errorf("invalid tool arguments: %w", err)
	}
	return cs.validate(value, "arguments", 0)
}

func compileSchema(value any, depth int) (*compiledSchema, error) {
	if depth > 64 {
		return nil, fmt.Errorf("schema nesting exceeds 64")
	}
	if b, ok := value.(bool); ok {
		return &compiledSchema{isBool: true, boolVal: b}, nil
	}
	s, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("schema must be an object or boolean")
	}
	cs := &compiledSchema{}
	for key, v := range s {
		switch key {
		case "$schema", "$id", "$comment", "title", "description", "default", "examples", "deprecated", "readOnly", "writeOnly":
		case "type":
			var types []any
			if name, ok := v.(string); ok {
				types = []any{name}
			} else {
				types, ok = v.([]any)
				if !ok || len(types) == 0 {
					return nil, fmt.Errorf("schema type must be a name or nonempty array")
				}
			}
			var mask uint8
			for _, name := range types {
				switch name {
				case "object":
					mask |= typeObject
				case "array":
					mask |= typeArray
				case "string":
					mask |= typeString
				case "integer":
					mask |= typeInteger
				case "number":
					mask |= typeNumber
				case "boolean":
					mask |= typeBoolean
				case "null":
					mask |= typeNull
				default:
					return nil, fmt.Errorf("unsupported schema type %v", name)
				}
			}
			cs.hasType = true
			cs.typeMask = mask
			cs.typeDesc = v
		case "properties":
			props, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("schema properties must be an object")
			}
			cs.properties = make(map[string]*compiledSchema, len(props))
			for k, child := range props {
				compiled, err := compileSchema(child, depth+1)
				if err != nil {
					return nil, err
				}
				cs.properties[k] = compiled
			}
		case "items", "additionalProperties", "not":
			compiled, err := compileSchema(v, depth+1)
			if err != nil {
				return nil, err
			}
			switch key {
			case "items":
				cs.items = compiled
			case "additionalProperties":
				cs.addlProps = compiled
			case "not":
				cs.not = compiled
			}
		case "required":
			names, ok := v.([]any)
			if !ok {
				return nil, fmt.Errorf("schema required must be an array")
			}
			cs.required = make([]string, len(names))
			for i, name := range names {
				str, ok := name.(string)
				if !ok {
					return nil, fmt.Errorf("schema required entries must be strings")
				}
				cs.required[i] = str
			}
		case "allOf", "anyOf", "oneOf":
			children, ok := v.([]any)
			if !ok || len(children) == 0 {
				return nil, fmt.Errorf("schema %s must be a nonempty array", key)
			}
			compiled := make([]*compiledSchema, len(children))
			for i, child := range children {
				c, err := compileSchema(child, depth+1)
				if err != nil {
					return nil, err
				}
				compiled[i] = c
			}
			switch key {
			case "allOf":
				cs.allOf = compiled
			case "anyOf":
				cs.anyOf = compiled
			case "oneOf":
				cs.oneOf = compiled
			}
		case "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum":
			n, ok := number(v)
			if !ok {
				return nil, fmt.Errorf("schema %s must be a number", key)
			}
			switch key {
			case "minimum":
				cs.minimum = n
			case "maximum":
				cs.maximum = n
			case "exclusiveMinimum":
				cs.exclMinimum = n
			case "exclusiveMaximum":
				cs.exclMaximum = n
			}
		case "minItems", "maxItems", "minLength", "maxLength":
			n, ok := number(v)
			if !ok || n.Sign() < 0 || !n.IsInt() {
				return nil, fmt.Errorf("schema %s must be a nonnegative integer", key)
			}
			switch key {
			case "minItems":
				cs.minItems = n
			case "maxItems":
				cs.maxItems = n
			case "minLength":
				cs.minLength = n
			case "maxLength":
				cs.maxLength = n
			}
		case "pattern":
			pattern, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("schema pattern must be a string")
			}
			re, err := regexp.Compile(pattern)
			if err != nil {
				return nil, fmt.Errorf("invalid schema pattern: %w", err)
			}
			cs.pattern = re
		case "enum":
			options, ok := v.([]any)
			if !ok || len(options) == 0 {
				return nil, fmt.Errorf("schema enum must be a nonempty array")
			}
			cs.enum = options
		case "const":
			cs.hasConst = true
			cs.constVal = v
		default:
			return nil, fmt.Errorf("unsupported schema keyword %q", key)
		}
	}
	return cs, nil
}

func (cs *compiledSchema) validate(value any, path string, depth int) error {
	if depth > 64 {
		return fmt.Errorf("%s exceeds schema nesting limit", path)
	}
	if cs.isBool {
		if !cs.boolVal {
			return fmt.Errorf("%s is forbidden", path)
		}
		return nil
	}
	if cs.hasType {
		matched := false
		switch value.(type) {
		case map[string]any:
			matched = cs.typeMask&typeObject != 0
		case []any:
			matched = cs.typeMask&typeArray != 0
		case string:
			matched = cs.typeMask&typeString != 0
		case json.Number:
			if cs.typeMask&typeNumber != 0 {
				matched = true
			} else if cs.typeMask&typeInteger != 0 {
				n, ok := number(value)
				matched = ok && n.IsInt()
			}
		case bool:
			matched = cs.typeMask&typeBoolean != 0
		case nil:
			matched = cs.typeMask&typeNull != 0
		}
		if !matched {
			return fmt.Errorf("%s must have type %v", path, cs.typeDesc)
		}
	}
	if len(cs.enum) > 0 {
		matched := false
		for _, option := range cs.enum {
			if equalJSON(option, value) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s must match an enum value", path)
		}
	}
	if cs.hasConst && !equalJSON(cs.constVal, value) {
		return fmt.Errorf("%s must match its constant", path)
	}
	if len(cs.allOf) > 0 {
		for _, child := range cs.allOf {
			if child.validate(value, path, depth+1) != nil {
				return fmt.Errorf("%s fails allOf", path)
			}
		}
	}
	if len(cs.anyOf) > 0 {
		matched := false
		for _, child := range cs.anyOf {
			if child.validate(value, path, depth+1) == nil {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s fails anyOf", path)
		}
	}
	if len(cs.oneOf) > 0 {
		matched := 0
		for _, child := range cs.oneOf {
			if child.validate(value, path, depth+1) == nil {
				matched++
			}
		}
		if matched != 1 {
			return fmt.Errorf("%s fails oneOf", path)
		}
	}
	if cs.not != nil && cs.not.validate(value, path, depth+1) == nil {
		return fmt.Errorf("%s matches a forbidden schema", path)
	}
	switch v := value.(type) {
	case map[string]any:
		for _, name := range cs.required {
			if _, ok := v[name]; !ok {
				return fmt.Errorf("%s.%s is required", path, name)
			}
		}
		for name, item := range v {
			child, known := cs.properties[name]
			if !known {
				if cs.addlProps == nil {
					continue
				}
				child = cs.addlProps
			}
			if err := child.validate(item, path+"."+name, depth+1); err != nil {
				return err
			}
		}
	case []any:
		if err := checkBounds(cs.minItems, cs.maxItems, "Items", len(v), path); err != nil {
			return err
		}
		if cs.items != nil {
			for i, item := range v {
				if err := cs.items.validate(item, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
					return err
				}
			}
		}
	case string:
		if cs.minLength != nil || cs.maxLength != nil {
			if err := checkBounds(cs.minLength, cs.maxLength, "Length", utf8.RuneCountInString(v), path); err != nil {
				return err
			}
		}
		if cs.pattern != nil && !cs.pattern.MatchString(v) {
			return fmt.Errorf("%s does not match pattern", path)
		}
	case json.Number:
		if cs.minimum != nil || cs.maximum != nil || cs.exclMinimum != nil || cs.exclMaximum != nil {
			n, _ := number(v)
			if cs.minimum != nil && n.Cmp(cs.minimum) < 0 {
				return fmt.Errorf("%s violates minimum", path)
			}
			if cs.maximum != nil && n.Cmp(cs.maximum) > 0 {
				return fmt.Errorf("%s violates maximum", path)
			}
			if cs.exclMinimum != nil && n.Cmp(cs.exclMinimum) <= 0 {
				return fmt.Errorf("%s violates exclusiveMinimum", path)
			}
			if cs.exclMaximum != nil && n.Cmp(cs.exclMaximum) >= 0 {
				return fmt.Errorf("%s violates exclusiveMaximum", path)
			}
		}
	}
	return nil
}

func checkBounds(minLimit, maxLimit *big.Rat, suffix string, size int, path string) error {
	if minLimit == nil && maxLimit == nil {
		return nil
	}
	var sz big.Rat
	sz.SetInt64(int64(size))
	if minLimit != nil && sz.Cmp(minLimit) < 0 {
		return fmt.Errorf("%s violates min%s", path, suffix)
	}
	if maxLimit != nil && sz.Cmp(maxLimit) > 0 {
		return fmt.Errorf("%s violates max%s", path, suffix)
	}
	return nil
}

// Keep decimal precision during validation, including integers above 2^53.
// Reject numbers outside the finite float64 range used by plugin JavaScript;
// this also bounds exponent expansion when constructing exact rationals.
func number(value any) (*big.Rat, bool) {
	n, ok := value.(json.Number)
	if !ok {
		return nil, false
	}
	s := n.String()
	// Fast path for plain base-10 integers up to 18 digits (no decimal point or exponent).
	if len(s) > 0 && len(s) <= 18 {
		if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
			return new(big.Rat).SetInt64(iv), true
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil, false
	}
	if f == 0 {
		// ParseFloat allows underflow and enormous exponents on zero.
		// Handle zero without expanding the exponent; reject underflow
		// before constructing a potentially enormous denominator.
		for _, digit := range s {
			if digit == 'e' || digit == 'E' {
				break
			}
			if digit >= '1' && digit <= '9' {
				return nil, false
			}
		}
		return new(big.Rat), true
	}
	r, ok := new(big.Rat).SetString(s)
	return r, ok
}

func decodeJSON(raw []byte, out *any) error {
	return decodeJSONReader(bytes.NewReader(raw), out)
}

func decodeJSONString(raw string, out *any) error {
	return decodeJSONReader(strings.NewReader(raw), out)
}

func decodeJSONReader(r io.Reader, out *any) error {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("malformed JSON: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("malformed JSON")
	}
	var check func(any) error
	check = func(v any) error {
		switch x := v.(type) {
		case json.Number:
			if _, ok := number(x); !ok {
				return fmt.Errorf("number outside supported finite range")
			}
		case map[string]any:
			for _, child := range x {
				if err := check(child); err != nil {
					return err
				}
			}
		case []any:
			for _, child := range x {
				if err := check(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return check(*out)
}

func equalJSON(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		left, ok := number(x)
		right, other := number(b)
		return ok && other && left.Cmp(right) == 0
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for key, value := range x {
			other, ok := y[key]
			if !ok || !equalJSON(value, other) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i, value := range x {
			if !equalJSON(value, y[i]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(a, b)
}
