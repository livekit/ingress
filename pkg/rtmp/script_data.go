// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package rtmp

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/livekit/go-amf0"
	flvamf0 "github.com/yutopp/go-amf0"
	flvtag "github.com/yutopp/go-flv/tag"
)

// decodeScriptData replaces flvtag.DecodeScriptData, whose AMF0 decoder has no nesting limit.
func decodeScriptData(payload []byte) (*flvtag.ScriptData, error) {
	dec := amf0.NewDecoder(bytes.NewReader(payload))

	objects := make(map[string]flvamf0.ECMAArray)
	for {
		var key string
		if err := dec.Decode(&key); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("failed to decode key: %w", err)
		}

		var value amf0.ECMAArray
		if err := dec.Decode(&value); err != nil {
			return nil, fmt.Errorf("failed to decode value: %w", err)
		}

		objects[key] = toFLVValue(value).(flvamf0.ECMAArray)
	}

	return &flvtag.ScriptData{Objects: objects}, nil
}

// toFLVValue converts ECMA arrays to the go-flv encoder's type, which it
// matches by exact type when choosing between an ECMA array and an object.
func toFLVValue(v interface{}) interface{} {
	switch v := v.(type) {
	case amf0.ECMAArray:
		if v == nil {
			return flvamf0.ECMAArray(nil)
		}
		m := make(flvamf0.ECMAArray, len(v))
		for k, e := range v {
			m[k] = toFLVValue(e)
		}
		return m
	case map[string]interface{}:
		for k, e := range v {
			v[k] = toFLVValue(e)
		}
		return v
	case []interface{}:
		for i, e := range v {
			v[i] = toFLVValue(e)
		}
		return v
	default:
		return v
	}
}
