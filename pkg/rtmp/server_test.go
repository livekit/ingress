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
	"io"
	"sync"
	"testing"
	"time"

	"github.com/livekit/go-amf0"
	"github.com/livekit/go-flv"
	flvtag "github.com/livekit/go-flv/tag"
	rtmpmsg "github.com/livekit/go-rtmp/message"
	"github.com/stretchr/testify/require"
)

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

type kv struct {
	key   string
	value interface{}
}

// onMetaData encodes an onMetaData payload with properties in order, unlike encoding a map.
func onMetaData(t *testing.T, props ...kv) []byte {
	var buf bytes.Buffer
	enc := amf0.NewEncoder(&buf)
	require.NoError(t, enc.Encode("onMetaData"))
	buf.Write([]byte{byte(amf0.MarkerEcmaArray), 0, 0, 0, byte(len(props))})
	for _, p := range props {
		buf.Write([]byte{0, byte(len(p.key))})
		buf.WriteString(p.key)
		require.NoError(t, enc.Encode(p.value))
	}
	buf.Write([]byte{0, 0, byte(amf0.MarkerObjectEnd)})
	return buf.Bytes()
}

// setDataFrame passes payload through OnSetDataFrame and returns the FLV it forwards.
func setDataFrame(t *testing.T, payload []byte) *flv.Decoder {
	h := NewRTMPHandler()
	var out bytes.Buffer
	require.NoError(t, h.mediaBuffer.SetWriter(nopWriteCloser{&out}))
	require.NoError(t, h.OnSetDataFrame(0, &rtmpmsg.NetStreamSetDataFrame{Payload: payload}))

	dec, err := flv.NewDecoder(&out)
	require.NoError(t, err)
	return dec
}

func TestOnSetDataFrameForwardsNestedMetadata(t *testing.T) {
	dec := setDataFrame(t, onMetaData(t,
		kv{"duration", 0.0},
		kv{"audio", amf0.ECMAArray{"codec": "mp4a"}},
		kv{"trackinfo", []interface{}{amf0.ECMAArray{"id": 1.0}}},
		kv{"keyframes", map[string]interface{}{"times": []interface{}{0.0, 2.0}}},
	))

	var tag flvtag.FlvTag
	require.NoError(t, dec.Decode(&tag))
	require.Equal(t, flvtag.TagTypeScriptData, tag.TagType)
	require.Equal(t, &flvtag.ScriptData{Objects: map[string]amf0.ECMAArray{
		"onMetaData": {
			"duration":  0.0,
			"audio":     amf0.ECMAArray{"codec": "mp4a"},
			"trackinfo": []interface{}{amf0.ECMAArray{"id": 1.0}},
			"keyframes": map[string]interface{}{"times": []interface{}{0.0, 2.0}},
		},
	}}, tag.Data)
}

func TestOnSetDataFrameDropsDeepNesting(t *testing.T) {
	nested := func(depth int) []byte {
		var buf bytes.Buffer
		require.NoError(t, amf0.NewEncoder(&buf).Encode("onMetaData"))
		for i := 0; i < depth; i++ {
			buf.Write([]byte{byte(amf0.MarkerEcmaArray), 0, 0, 0, 1, 0, 1, 'a'})
		}
		buf.WriteByte(byte(amf0.MarkerNull))
		for i := 0; i < depth; i++ {
			buf.Write([]byte{0, 0, byte(amf0.MarkerObjectEnd)})
		}
		return buf.Bytes()
	}

	var tag flvtag.FlvTag
	require.NoError(t, setDataFrame(t, nested(amf0.MaxNestingDepth)).Decode(&tag))
	require.Equal(t, flvtag.TagTypeScriptData, tag.TagType)

	require.Error(t, setDataFrame(t, nested(amf0.MaxNestingDepth+1)).Decode(&tag), "script data nested too deeply was forwarded")
}

// videoKeyFrame encodes an AVC keyframe with size bytes of data.
func videoKeyFrame(size int) io.Reader {
	return bytes.NewReader(append([]byte{0x17, 1, 0, 0, 0}, make([]byte, size)...))
}

func TestOnVideoAfterRelayClosed(t *testing.T) {
	h := NewRTMPHandler()
	pr, pw := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	require.NoError(t, h.SetWriter(pw))
	require.NoError(t, h.OnVideo(0, videoKeyFrame(100)))

	require.NoError(t, pr.Close())
	require.NoError(t, h.OnVideo(1, videoKeyFrame(100)))
}

func TestOnVideoPrerollOverflow(t *testing.T) {
	const frameSize = 1_000_000

	h := NewRTMPHandler()
	for i := range 15 {
		require.NoError(t, h.OnVideo(uint32(i), videoKeyFrame(frameSize)))
	}

	// what was buffered after the reset is a valid FLV stream
	var out bytes.Buffer
	require.NoError(t, h.SetWriter(nopWriteCloser{&out}))
	dec, err := flv.NewDecoder(&out)
	require.NoError(t, err)

	var tag flvtag.FlvTag
	require.NoError(t, dec.Decode(&tag))
	require.Equal(t, flvtag.TagTypeVideo, tag.TagType)
}

// closedRelay fails writes like a closed pipe, and is detached from h while the first tag is
// written.
type closedRelay struct {
	h        *RTMPHandler
	once     sync.Once
	detached chan error
}

func (r *closedRelay) Write(p []byte) (int, error) {
	// The first tag is preceded by a 4 byte size, then written as a body and a size. Detaching
	// from the leading size makes SetWriter wait through the body write, long enough for its
	// mutex to be handed over before the trailing size.
	if len(p) == 4 {
		r.once.Do(func() {
			go func() { r.detached <- r.h.SetWriter(nil) }()
		})
	}
	time.Sleep(10 * time.Millisecond)
	return 0, io.ErrClosedPipe
}

func (r *closedRelay) Close() error { return nil }

func TestRelayDetachedDuringTag(t *testing.T) {
	h := NewRTMPHandler()
	relay := &closedRelay{h: h, detached: make(chan error, 1)}
	require.NoError(t, h.SetWriter(relay))
	require.NoError(t, h.OnVideo(0, videoKeyFrame(100)))
	require.NoError(t, <-relay.detached)
	require.NoError(t, h.OnVideo(1, videoKeyFrame(100)))

	// the next relay starts with a new FLV header
	var out bytes.Buffer
	require.NoError(t, h.SetWriter(nopWriteCloser{&out}))
	require.True(t, bytes.HasPrefix(out.Bytes(), []byte(flv.HeaderSignature)), "got % x", out.Bytes()[:min(out.Len(), 16)])
}
