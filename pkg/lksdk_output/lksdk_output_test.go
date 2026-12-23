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

package lksdk_output

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"

	protoCodecs "github.com/livekit/protocol/codecs"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"
)

// The publisher offer must advertise H.264 constrained baseline (42e01f) only:
// subscribers that cannot decode baseline (42001f) would otherwise receive it.
func TestPublishCodecsOfferH264ConstrainedBaseline(t *testing.T) {
	codecs := make([]webrtc.RTPCodecParameters, 0, len(publishCodecs))
	for i := range publishCodecs {
		codecs = append(codecs, protoCodecs.ToWebrtcCodecParameters(&publishCodecs[i]))
	}

	// the same settings as the WithCodecs options in NewLKSDKOutput
	transport, err := lksdk.NewPCTransport(lksdk.PCTransportParams{
		Codecs:               codecs,
		RTXForCodecs:         true,
		DefaultVideoFeedback: true,
	})
	require.NoError(t, err)
	transport.SetLogger(logger.GetLogger())
	t.Cleanup(func() { require.NoError(t, transport.Close()) })

	pc := transport.PeerConnection()
	for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeAudio, webrtc.RTPCodecTypeVideo} {
		_, err = pc.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionSendonly,
		})
		require.NoError(t, err)
	}

	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)

	var parsed sdp.SessionDescription
	require.NoError(t, parsed.UnmarshalString(offer.SDP))

	require.NotContains(t, offer.SDP, "42001f")

	var h264 []sdp.Codec
	rtxApts := make(map[string]bool)
	for _, md := range parsed.MediaDescriptions {
		if md.MediaName.Media != "video" {
			continue
		}
		for _, format := range md.MediaName.Formats {
			pt, err := strconv.ParseUint(format, 10, 8)
			require.NoError(t, err)
			codec, err := parsed.GetCodecForPayloadType(uint8(pt))
			require.NoError(t, err)
			switch strings.ToLower(codec.Name) {
			case "h264":
				h264 = append(h264, codec)
			case "rtx":
				rtxApts[codec.Fmtp] = true
			}
		}
	}

	require.Len(t, h264, 1)
	require.Contains(t, h264[0].Fmtp, "profile-level-id=42e01f")
	require.Contains(t, h264[0].Fmtp, "packetization-mode=1")
	require.Equal(t, []string{"goog-remb", "ccm fir", "nack", "nack pli", "transport-cc"}, h264[0].RTCPFeedback)
	require.True(t, rtxApts[fmt.Sprintf("apt=%d", h264[0].PayloadType)], "no RTX for H.264")
}
