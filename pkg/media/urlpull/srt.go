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

package urlpull

import (
	"context"
	"errors"

	"github.com/livekit/protocol/utils/netguard"

	ierrors "github.com/livekit/ingress/pkg/errors"
)

// A nil srtResolver uses net.DefaultResolver.
var srtResolver netguard.Resolver

func pinSRTURL(ctx context.Context, rawURL string) (string, error) {
	pinned, err := netguard.PinSRTURL(ctx, srtResolver, rawURL)
	switch {
	case err == nil:
		return pinned, nil
	case errors.Is(err, netguard.ErrInvalidSRTURL):
		return "", ierrors.ErrInvalidSRTURL
	case errors.Is(err, netguard.ErrBlockedAddress):
		return "", ierrors.ErrSRTHostNotAllowed
	default:
		return "", ierrors.ErrSRTHostUnresolved
	}
}
