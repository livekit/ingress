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
	"testing"

	"github.com/livekit/go-amf0"
	"github.com/stretchr/testify/require"
	flvamf0 "github.com/yutopp/go-amf0"
	flvtag "github.com/yutopp/go-flv/tag"
)

type kv struct {
	key   string
	value interface{}
}

// writeECMAArray writes properties in order, unlike encoding a map.
func writeECMAArray(t *testing.T, buf *bytes.Buffer, props ...kv) {
	enc := flvamf0.NewEncoder(buf)
	buf.Write([]byte{byte(flvamf0.MarkerEcmaArray), 0, 0, 0, byte(len(props))})
	for _, p := range props {
		buf.Write([]byte{0, byte(len(p.key))})
		buf.WriteString(p.key)
		require.NoError(t, enc.Encode(p.value))
	}
	buf.Write([]byte{0, 0, byte(flvamf0.MarkerObjectEnd)})
}

func TestDecodeScriptDataMatchesFLV(t *testing.T) {
	var buf bytes.Buffer
	enc := flvamf0.NewEncoder(&buf)

	require.NoError(t, enc.Encode("onMetaData"))
	writeECMAArray(t, &buf,
		kv{"keyframes", map[string]interface{}{
			"times":  []interface{}{0.0, 2.0},
			"tracks": []interface{}{flvamf0.ECMAArray{"id": 1.0}},
			"custom": flvamf0.ECMAArray{"a": "b"},
		}},
		kv{"duration", 0.0},
		kv{"encoder", "obs-output module"},
		kv{"stereo", true},
		kv{"nothing", nil},
	)

	require.NoError(t, enc.Encode("nested"))
	writeECMAArray(t, &buf, kv{"inner", flvamf0.ECMAArray{"a": "b"}})

	require.NoError(t, enc.Encode("empty"))
	require.NoError(t, enc.Encode(nil))

	var want flvtag.ScriptData
	require.NoError(t, flvtag.DecodeScriptData(bytes.NewReader(buf.Bytes()), &want))

	got, err := decodeScriptData(buf.Bytes())
	require.NoError(t, err)
	require.Equal(t, &want, got)
}

func TestDecodeScriptDataRejectsDeepNesting(t *testing.T) {
	nested := func(depth int) []byte {
		var buf bytes.Buffer
		require.NoError(t, flvamf0.NewEncoder(&buf).Encode("onMetaData"))
		for i := 0; i < depth; i++ {
			buf.Write([]byte{byte(flvamf0.MarkerEcmaArray), 0, 0, 0, 1, 0, 1, 'a'})
		}
		buf.WriteByte(byte(flvamf0.MarkerNull))
		for i := 0; i < depth; i++ {
			buf.Write([]byte{0, 0, byte(flvamf0.MarkerObjectEnd)})
		}
		return buf.Bytes()
	}

	_, err := decodeScriptData(nested(amf0.MaxNestingDepth))
	require.NoError(t, err)

	_, err = decodeScriptData(nested(amf0.MaxNestingDepth + 1))
	require.ErrorIs(t, err, amf0.ErrNestingTooDeep)
}
