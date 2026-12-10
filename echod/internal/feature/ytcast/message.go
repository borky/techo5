//go:build !dot && !panel

package ytcast

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// message is one message from YouTube's side of the session: its number, its name, and what it
// carries (most carry one object of string fields; the session's own carry plain values).
type message struct {
	aid  int
	name string
	args []json.RawMessage
}

// fields is a message's object of fields, as strings: the phones send numbers as strings too, and a
// field that is not a string is kept as its JSON.
func (m message) fields() map[string]string {
	out := map[string]string{}
	if len(m.args) == 0 {
		return out
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(m.args[0], &obj) != nil {
		return out
	}
	for k, v := range obj {
		var s string
		if json.Unmarshal(v, &s) == nil {
			out[k] = s
		} else {
			out[k] = string(v)
		}
	}
	return out
}

// each reads the session's chunks from r until it ends, calling got for each message as it arrives.
// A chunk is its length on a line, then a JSON array of messages, each [number, [name, args...]]. The
// length is not needed: JSON says where each value ends, and the lengths count UTF-16 units, which a
// byte reader would have to work out.
func each(r io.Reader, got func(message)) error {
	dec := json.NewDecoder(r)
	for {
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if len(v) == 0 || v[0] != '[' {
			continue // the chunk's length
		}
		var batch []json.RawMessage
		if err := json.Unmarshal(v, &batch); err != nil {
			return err
		}
		for _, raw := range batch {
			m, err := one(raw)
			if err != nil {
				continue
			}
			got(m)
		}
	}
}

// parse is every message in r.
func parse(r io.Reader) ([]message, error) {
	var out []message
	err := each(r, func(m message) { out = append(out, m) })
	return out, err
}

// one is a single [number, [name, args...]].
func one(raw json.RawMessage) (message, error) {
	var pair []json.RawMessage
	if err := json.Unmarshal(raw, &pair); err != nil || len(pair) != 2 {
		return message{}, fmt.Errorf("not a message: %.60s", raw)
	}
	var aid json.Number
	if err := json.Unmarshal(pair[0], &aid); err != nil {
		return message{}, err
	}
	n, err := strconv.Atoi(aid.String())
	if err != nil {
		return message{}, err
	}
	var body []json.RawMessage
	if err := json.Unmarshal(pair[1], &body); err != nil || len(body) == 0 {
		return message{}, fmt.Errorf("no body: %.60s", raw)
	}
	var name string
	if err := json.Unmarshal(body[0], &name); err != nil {
		return message{}, err
	}
	return message{aid: n, name: name, args: body[1:]}, nil
}
