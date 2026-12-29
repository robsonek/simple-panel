package texts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"time"
)

// A text can be kept in the database with its key and its values, such as the title of a job, and is written later in the
// language of whoever reads it.

type storedText struct {
	Key    string                     `json:"key"`
	Values map[string]json.RawMessage `json:"values,omitempty"`
}

type storedTime struct {
	Time time.Time `json:"time"`
}

// Marshal returns a text as JSON, for Unmarshal. It has to come from Of. Its values can be strings, whole numbers, times, names
// with a String such as a domain, lists, and other texts of these kinds.
func Marshal(t Text) (string, error) {
	if _, ok := t.(*keyed); !ok {
		return "", fmt.Errorf("texts: a %T cannot be stored", t)
	}
	data, err := marshal(t)
	return string(data), err
}

func marshal(value any) (json.RawMessage, error) {
	switch v := value.(type) {
	case *keyed:
		if v == nil || len(v.pairs)%2 != 0 {
			return nil, errors.New("texts: there is no text to store")
		}
		stored := storedText{v.key, map[string]json.RawMessage{}}
		for i := 0; i < len(v.pairs); i += 2 {
			name, _ := v.pairs[i].(string)
			one, err := marshal(v.pairs[i+1])
			if err != nil {
				return nil, fmt.Errorf("%s of %s: %w", name, v.key, err)
			}
			stored.Values[name] = one
		}
		return json.Marshal(stored)
	case verbatim:
		return json.Marshal(string(v))
	case time.Time:
		return json.Marshal(storedTime{v.UTC()})
	case Text, error, time.Duration, *time.Time:
		return nil, fmt.Errorf("texts: a %T cannot be stored", value)
	case fmt.Stringer:
		if of := reflect.ValueOf(v); of.Kind() == reflect.Pointer && of.IsNil() {
			return nil, fmt.Errorf("texts: a %T that is nil cannot be stored", value)
		}
		return json.Marshal(v.String())
	}
	if _, _, whole := integer(value); whole {
		return json.Marshal(value)
	}
	switch of := reflect.ValueOf(value); of.Kind() {
	case reflect.String:
		return json.Marshal(of.String())
	case reflect.Slice:
		list := make([]json.RawMessage, of.Len())
		for i := range list {
			var err error
			if list[i], err = marshal(of.Index(i).Interface()); err != nil {
				return nil, err
			}
		}
		return json.Marshal(list)
	}
	return nil, fmt.Errorf("texts: a %T cannot be stored", value)
}

// Unmarshal returns the text that Marshal has written. Whether a language has it, and with these values, shows when it is
// written: another version of the panel can have stored it.
func Unmarshal(data string) (Text, error) {
	value, err := unmarshal(json.RawMessage(data))
	if err != nil {
		return nil, err
	}
	if t, ok := value.(*keyed); ok {
		return t, nil
	}
	return nil, errors.New("texts: this is no stored text")
}

func unmarshal(data json.RawMessage) (any, error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, errors.New("texts: nothing is stored")
	}
	switch data[0] {
	case '"':
		var words string
		err := json.Unmarshal(data, &words)
		return words, err
	case '[':
		var list []json.RawMessage
		if err := json.Unmarshal(data, &list); err != nil {
			return nil, err
		}
		values := make([]any, len(list))
		for i, one := range list {
			var err error
			if values[i], err = unmarshal(one); err != nil {
				return nil, err
			}
		}
		return values, nil
	case '{':
		var stored struct {
			storedText
			Time *time.Time `json:"time"`
		}
		if err := json.Unmarshal(data, &stored); err != nil {
			return nil, err
		}
		if stored.Time != nil {
			return *stored.Time, nil
		}
		if !key.MatchString(stored.Key) {
			return nil, errors.New("texts: a stored text has no key")
		}
		text := &keyed{key: stored.Key}
		for name, one := range stored.Values {
			value, err := unmarshal(one)
			if err != nil {
				return nil, err
			}
			text.pairs = append(text.pairs, name, value)
		}
		return text, nil
	}
	number, err := strconv.ParseInt(string(data), 10, 64) // which refuses null and a fraction
	return number, err
}
