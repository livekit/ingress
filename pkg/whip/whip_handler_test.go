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

package whip

import (
	"testing"

	"github.com/pion/sdp/v3"
	"github.com/stretchr/testify/require"
)

func TestIsDTLSServerForOffer(t *testing.T) {
	media := func(attrs ...sdp.Attribute) *sdp.MediaDescription {
		return &sdp.MediaDescription{Attributes: attrs}
	}
	setup := func(v string) sdp.Attribute {
		return sdp.Attribute{Key: sdp.AttrKeyConnectionSetup, Value: v}
	}

	for _, tc := range []struct {
		name     string
		media    []*sdp.MediaDescription
		expected bool
	}{
		{"actpass", []*sdp.MediaDescription{media(setup("actpass"))}, false},
		{"active", []*sdp.MediaDescription{media(setup("active"))}, true},
		{"passive", []*sdp.MediaDescription{media(setup("passive"))}, false},
		{"no setup", []*sdp.MediaDescription{media()}, false},
		{"first setup wins", []*sdp.MediaDescription{media(), media(setup("active")), media(setup("actpass"))}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, isDTLSServerForOffer(&sdp.SessionDescription{MediaDescriptions: tc.media}))
		})
	}
}
