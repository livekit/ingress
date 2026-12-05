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

//go:build integration

package test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
)

// These match the mediamtx service and build/test/mediamtx.yml.
const (
	srtRelayHost           = "mediamtx"
	srtRelayPort           = 8890
	srtRelayAPI            = "http://mediamtx:9997"
	srtEncryptedPrefix     = "encrypted-"
	srtRelayPassphrase     = "ingress-integration"
	srtRelayReadyTimeout   = 30 * time.Second
	srtRelayRequestTimeout = 2 * time.Second
)

// srtRelay publishes a test pattern into the relay over SRT, and the ingress
// pulls it back out with an srt:// URL.
type srtRelay struct {
	encrypted bool
	proc      *publisher
}

func (*srtRelay) pulls() bool { return true }

func (s *srtRelay) url(t *testing.T, _ *Runner, streamKey string) string {
	path := streamKey
	if s.encrypted {
		path = srtEncryptedPrefix + streamKey
	}

	requireRelayAnswers(t)

	// -e ends the stream cleanly when the publisher is interrupted. The muxer
	// latency holds its first output until the audio encoder has produced, since
	// the relay ignores a track added to the program after it starts reading.
	s.proc = publish(t, "gst-launch-1.0", strings.Fields(fmt.Sprintf(
		"-e mpegtsmux name=mux latency=500000000 ! srtsink uri=%q "+
			"audiotestsrc is-live=true freq=200 ! faac ! mux. "+
			"videotestsrc pattern=ball is-live=true ! video/x-raw,width=1280,height=720 "+
			"! x264enc speed-preset=3 tune=zerolatency key-int-max=30 ! mux.",
		s.srtURL("publish", path)))...)

	awaitRelayPath(t, s.proc, path)

	return s.srtURL("read", path)
}

func (s *srtRelay) srtURL(action, path string) string {
	u := fmt.Sprintf("srt://%s:%d?streamid=%s:%s", srtRelayHost, srtRelayPort, action, path)
	if s.encrypted {
		u += "&passphrase=" + srtRelayPassphrase
	}
	return u
}

func (*srtRelay) publish(*testing.T, *livekit.IngressInfo) {}

func (s *srtRelay) endStream(t *testing.T) { s.proc.endStream(t) }

func requireRelayAnswers(t *testing.T) {
	t.Helper()

	client := &http.Client{Timeout: srtRelayRequestTimeout}
	require.Eventually(t, func() bool {
		resp, err := client.Get(srtRelayAPI + "/v3/paths/list")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, srtRelayReadyTimeout, statePoll, "the SRT relay API at %s did not answer", srtRelayAPI)
}

// awaitRelayPath waits until the relay has the publisher's audio and video, so
// the ingress never pulls a path with nothing on it.
func awaitRelayPath(t *testing.T, proc *publisher, path string) {
	t.Helper()

	client := &http.Client{Timeout: srtRelayRequestTimeout}
	var last string
	ready := func() bool {
		resp, err := client.Get(srtRelayAPI + "/v3/paths/get/" + path)
		if err != nil {
			last = err.Error()
			return false
		}
		defer resp.Body.Close()

		var p struct {
			Online bool              `json:"online"`
			Tracks []json.RawMessage `json:"tracks2"`
		}
		if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&p) != nil {
			last = resp.Status
			return false
		}
		last = fmt.Sprintf("online=%t tracks=%d", p.Online, len(p.Tracks))
		return p.Online && len(p.Tracks) == 2
	}

	timeout := time.After(srtRelayReadyTimeout)
	for !ready() {
		select {
		case <-proc.exited:
			t.Fatalf("the SRT publisher exited before going live on the relay at %q: %s", path, last)
		case <-timeout:
			t.Fatalf("the SRT publisher was not live on the relay at %q within %s: %s",
				path, srtRelayReadyTimeout, last)
		case <-time.After(statePoll):
		}
	}
}
