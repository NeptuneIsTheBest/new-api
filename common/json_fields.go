package common

import (
	"encoding/binary"
	"errors"
	"io"
	"sync"
)

// ErrInvalidJSON indicates invalid syntax or more than one JSON document.
var ErrInvalidJSON = errors.New("invalid JSON request body")

// JSONStringField describes the first occurrence of a selected top-level key.
// Count includes escaped spellings of that key. Missing fields have Count zero;
// non-string, non-null values are validated but never materialized.
type JSONStringField struct {
	Value    string
	Count    int
	IsString bool
	IsNull   bool
}

// ReadBodyJSONTopLevelStrings scans immutable memory bodies in place and disk
// bodies through an independent reader, leaving the storage cursor untouched.
// A non-object root returns a nil map, distinct from an object with missing keys.
func ReadBodyJSONTopLevelStrings(storage BodyStorage, names ...string) (map[string]JSONStringField, error) {
	if storage.IsDisk() {
		reader, err := storage.NewReader()
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		return ReadJSONTopLevelStrings(reader, names...)
	}
	data, err := storage.Bytes()
	if err != nil {
		return nil, err
	}
	scanner := jsonFieldScanner{buf: data}
	return scanner.topLevelStrings(names)
}

// ReadJSONTopLevelStrings validates one complete JSON document and extracts
// selected string fields. Unlike Decoder.Decode or Token, it does not buffer
// ignored values, including individual large strings and numbers. Memory is
// bounded by the reader buffer, nesting depth and the selected string values.
// Like ReadBodyJSONTopLevelStrings, it returns a nil map for a non-object root.
func ReadJSONTopLevelStrings(reader io.Reader, names ...string) (map[string]JSONStringField, error) {
	scanner := jsonFieldScanner{reader: reader}
	return scanner.topLevelStrings(names)
}

func (s *jsonFieldScanner) topLevelStrings(names []string) (map[string]JSONStringField, error) {
	s.fields = make(map[string]JSONStringField, len(names))
	for _, name := range names {
		s.fields[name] = JSONStringField{}
		s.maxKeyLen = max(s.maxKeyLen, len(name))
	}
	if err := s.document(nil); err != nil {
		return nil, err
	}
	return s.fields, nil
}

// ReadJSONLastObjectBool reports whether the last memberKey in the last
// top-level objectKey is the literal true. Both names are case-sensitive
// after unescaping. Values outside the lookup are streamed past.
func ReadJSONLastObjectBool(reader io.Reader, objectKey, memberKey string) (bool, error) {
	scanner := jsonFieldScanner{
		reader:    reader,
		maxKeyLen: max(len(objectKey), len(memberKey)),
	}
	if err := scanner.document([]string{objectKey, memberKey}); err != nil {
		return false, err
	}
	return scanner.lastBool, nil
}

type jsonFieldBuffer [32 << 10]byte

var jsonFieldBuffers = sync.Pool{
	New: func() any { return new(jsonFieldBuffer) },
}

type jsonFieldScanner struct {
	buf       []byte
	pos       int
	reader    io.Reader
	readErr   error
	fields    map[string]JSONStringField
	maxKeyLen int
	lastBool  bool
}

// refill is called only after consuming the current window. A reader may
// return its final bytes and an error together; process the bytes first.
func (s *jsonFieldScanner) refill() error {
	if s.reader == nil {
		return io.EOF
	}
	if s.readErr != nil {
		return s.readErr
	}
	s.pos = 0
	for range 100 { // Same empty-read limit as bufio.Reader.
		n, err := s.reader.Read(s.buf[:cap(s.buf)])
		s.buf = s.buf[:n]
		s.readErr = err
		if n > 0 {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return io.ErrNoProgress
}

func (s *jsonFieldScanner) document(boolPath []string) error {
	if s.reader != nil {
		// Unmarshal owns the decoded strings, so no result aliases this buffer.
		buf := jsonFieldBuffers.Get().(*jsonFieldBuffer)
		defer jsonFieldBuffers.Put(buf)
		s.buf = buf[:0]
	}
	_, kind, err := s.value(boolPath, false, 0)
	if err == io.EOF {
		return ErrInvalidJSON
	}
	if err != nil {
		return err
	}
	if kind != '{' {
		s.fields = nil
	}
	_, err = s.next()
	if err == io.EOF {
		return nil
	}
	if err == nil {
		return ErrInvalidJSON
	}
	return err
}

func (s *jsonFieldScanner) peek() (byte, error) {
	if s.pos == len(s.buf) {
		if err := s.refill(); err != nil {
			return 0, err
		}
	}
	return s.buf[s.pos], nil
}

func (s *jsonFieldScanner) next() (byte, error) {
	for {
		for s.pos < len(s.buf) {
			b := s.buf[s.pos]
			s.pos++
			if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
				return b, nil
			}
		}
		if err := s.refill(); err != nil {
			return 0, err
		}
	}
}

func (s *jsonFieldScanner) value(boolPath []string, capture bool, depth int) (string, byte, error) {
	first, err := s.next()
	if err != nil {
		return "", 0, err
	}
	switch first {
	case '"':
		limit := 0
		if capture {
			limit = -1
		}
		raw, err := s.stringValue(limit)
		if err != nil || !capture {
			return "", first, err
		}
		var value string
		if err := Unmarshal(raw, &value); err != nil {
			return "", first, ErrInvalidJSON
		}
		return value, first, nil
	case '{', '[':
		// Match the standard JSON codec's nesting bound, without recursing
		// indefinitely on hostile input that the downstream codec rejects.
		if depth >= 10000 {
			return "", first, ErrInvalidJSON
		}
		if first == '{' {
			return "", first, s.object(boolPath, depth+1)
		}
		return "", first, s.array(depth + 1)
	case 'n', 't', 'f':
		tail := "ull"
		if first == 't' {
			tail = "rue"
		} else if first == 'f' {
			tail = "alse"
		}
		for i := range len(tail) {
			b, err := s.peek()
			if err != nil {
				return "", first, err
			}
			if b != tail[i] {
				return "", first, ErrInvalidJSON
			}
			s.pos++
		}
		return "", first, nil
	default:
		if first == '-' || first >= '0' && first <= '9' {
			return "", first, s.number(first)
		}
		return "", first, ErrInvalidJSON
	}
}

func (s *jsonFieldScanner) object(boolPath []string, depth int) error {
	b, err := s.next()
	if err != nil || b == '}' {
		return err
	}
	var stringFields map[string]JSONStringField
	if depth == 1 {
		stringFields = s.fields
	}
	keyLimit := 0
	if len(stringFields) > 0 || len(boolPath) > 0 {
		// Each byte of a matching key can use at most one six-byte \u escape.
		keyLimit = s.maxKeyLen*6 + 2
	}
	for {
		if b != '"' {
			return ErrInvalidJSON
		}
		rawKey, err := s.stringValue(keyLimit)
		if err != nil {
			return err
		}
		var key string
		if rawKey != nil {
			if err := Unmarshal(rawKey, &key); err != nil {
				return ErrInvalidJSON
			}
		}
		if b, err = s.next(); err != nil {
			return err
		} else if b != ':' {
			return ErrInvalidJSON
		}
		field, selected := stringFields[key]
		selected = selected && rawKey != nil
		matchBool := len(boolPath) > 0 && rawKey != nil && key == boolPath[0]
		var childPath []string
		if matchBool {
			// A later parent replaces the previous one even if empty or null.
			s.lastBool = false
			childPath = boolPath[1:]
		}
		value, kind, err := s.value(childPath, selected && field.Count == 0, depth)
		if err != nil {
			return err
		}
		if matchBool && len(childPath) == 0 {
			s.lastBool = kind == 't'
		}
		if selected {
			if field.Count == 0 {
				field.Value, field.IsString, field.IsNull = value, kind == '"', kind == 'n'
			}
			field.Count++
			stringFields[key] = field
		}
		b, err = s.next()
		if err != nil || b == '}' {
			return err
		}
		if b != ',' {
			return ErrInvalidJSON
		}
		b, err = s.next()
		if err != nil {
			return err
		}
	}
}

func (s *jsonFieldScanner) array(depth int) error {
	b, err := s.next()
	if err != nil || b == ']' {
		return err
	}
	s.pos--
	for {
		if _, _, err := s.value(nil, false, depth); err != nil {
			return err
		}
		b, err = s.next()
		if err != nil || b == ']' {
			return err
		}
		if b != ',' {
			return ErrInvalidJSON
		}
	}
}

// jsonStringRun returns the length of the prefix without quotes, backslashes
// or control bytes. Subtracting a threshold sets the high bit of a smaller
// byte. XOR turns the two exact matches into zero-byte checks. A borrow can
// flag another byte in the same word, so inspect the first flagged word below.
func jsonStringRun(data []byte) int {
	const ones uint64 = 0x0101010101010101
	i := 0
	for len(data)-i >= 8 {
		word := binary.LittleEndian.Uint64(data[i:])
		quote := word ^ ('"' * ones)
		slash := word ^ ('\\' * ones)
		control := (word - 0x20*ones) &^ word
		special := control | (quote-ones)&^quote | (slash-ones)&^slash
		if special&(0x80*ones) != 0 {
			break
		}
		i += 8
	}
	for i < len(data) {
		b := data[i]
		if b == '"' || b == '\\' || b < 0x20 {
			break
		}
		i++
	}
	return i
}

// stringValue starts after the opening quote. A zero limit skips, a negative
// limit captures, and a positive limit drops keys too long to match a selector.
// The result may borrow the current window and must be decoded before refill.
func (s *jsonFieldScanner) stringValue(limit int) ([]byte, error) {
	var raw []byte
	start := s.pos - 1
	escaped, unicodeLeft := false, 0
	for {
		if !escaped && unicodeLeft == 0 {
			s.pos += jsonStringRun(s.buf[s.pos:])
		}
		if s.pos == len(s.buf) {
			part := s.buf[start:s.pos]
			if limit > 0 && len(raw)+len(part) >= limit {
				// The closing quote alone would exceed the limit.
				limit, raw = 0, nil
			}
			if limit != 0 {
				raw = append(raw, part...)
			}
			if err := s.refill(); err != nil {
				return nil, err
			}
			start = 0
			continue
		}
		b := s.buf[s.pos]
		s.pos++
		switch {
		case unicodeLeft > 0:
			if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F') {
				return nil, ErrInvalidJSON
			}
			unicodeLeft--
		case escaped:
			switch b {
			case 'u':
				unicodeLeft = 4
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			default:
				return nil, ErrInvalidJSON
			}
			escaped = false
		case b == '\\':
			escaped = true
		case b == '"':
			part := s.buf[start:s.pos]
			if limit == 0 || limit > 0 && len(raw)+len(part) > limit {
				return nil, nil
			}
			if raw == nil {
				return part, nil
			}
			return append(raw, part...), nil
		default:
			return nil, ErrInvalidJSON
		}
	}
}

func (s *jsonFieldScanner) number(first byte) error {
	// States are the last significant part read, avoiding numeric conversion
	// or retention of arbitrarily long numeric literals.
	state := byte('i') // integer digits
	if first == '-' || first == '0' {
		state = first
	}
	for {
		b, err := s.peek()
		if err != nil && err != io.EOF {
			return err
		}
		digit := b >= '0' && b <= '9'
		if digit && (state == 'i' || state == 'f' || state == 'x') {
			for s.pos < len(s.buf) && s.buf[s.pos] >= '0' && s.buf[s.pos] <= '9' {
				s.pos++
			}
			continue
		}
		switch state {
		case '-':
			if !digit {
				return ErrInvalidJSON
			}
			state = 'i'
			if b == '0' {
				state = '0'
			}
		case '0', 'i', 'f':
			switch {
			case b == '.' && state != 'f':
				state = '.'
			case b == 'e' || b == 'E':
				state = 'e'
			default:
				return nil
			}
		case '.':
			if !digit {
				return ErrInvalidJSON
			}
			state = 'f'
		case 'e':
			if b == '+' || b == '-' {
				state = 's'
			} else if digit {
				state = 'x'
			} else {
				return ErrInvalidJSON
			}
		case 's':
			if !digit {
				return ErrInvalidJSON
			}
			state = 'x'
		case 'x':
			return nil
		}
		s.pos++
	}
}
