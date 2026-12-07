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
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/psrpc"

	"github.com/livekit/ingress/pkg/config"
	"github.com/livekit/ingress/pkg/params"
)

const (
	testStreamKey  = "stream-key"
	testResourceID = "WH_resource"
)

func TestProxyHandlerRejectsWrongStreamKey(t *testing.T) {
	var mu sync.Mutex
	var sfuRequests []string
	sfu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sfuRequests = append(sfuRequests, r.Method)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer sfu.Close()

	bus := psrpc.NewLocalMessageBus()
	p := &params.Params{
		IngressInfo: &livekit.IngressInfo{
			IngressId: "IN_test",
			InputType: livekit.IngressInput_WHIP_INPUT,
			StreamKey: testStreamKey,
			State:     &livekit.IngressState{ResourceId: testResourceID},
		},
		Config: &config.Config{ServiceConfig: &config.ServiceConfig{}},
	}
	wh, err := NewProxyWHIPHandler(p, bus, "")
	require.NoError(t, err)
	h := wh.(*proxyWhipHandler)
	h.logger = logger.GetLogger()
	h.location, err = url.Parse(sfu.URL)
	require.NoError(t, err)
	defer h.Close()

	client, err := rpc.NewIngressHandlerClient(bus)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	opt := psrpc.WithRequestTimeout(time.Second)

	for _, key := range []string{"wrong-key", ""} {
		_, err = client.ICERestartWHIPResource(ctx, testResourceID, &rpc.ICERestartWHIPResourceRequest{
			ResourceId:           testResourceID,
			StreamKey:            key,
			RawTrickleIceSdpfrag: "a=ice-ufrag:u\r\na=ice-pwd:p\r\n",
		}, opt)
		requireNotFound(t, err)

		_, err = client.DeleteWHIPResource(ctx, testResourceID, &rpc.DeleteWHIPResourceRequest{
			ResourceId: testResourceID,
			StreamKey:  key,
		}, opt)
		requireNotFound(t, err)
	}

	require.False(t, h.done.IsBroken(), "session closed by a request with the wrong stream key")
	mu.Lock()
	require.Empty(t, sfuRequests, "request with the wrong stream key reached the SFU")
	mu.Unlock()

	_, err = client.ICERestartWHIPResource(ctx, testResourceID, &rpc.ICERestartWHIPResourceRequest{
		ResourceId:           testResourceID,
		StreamKey:            testStreamKey,
		RawTrickleIceSdpfrag: "a=ice-ufrag:u\r\na=ice-pwd:p\r\n",
	}, opt)
	require.NoError(t, err)

	_, err = client.DeleteWHIPResource(ctx, testResourceID, &rpc.DeleteWHIPResourceRequest{
		ResourceId: testResourceID,
		StreamKey:  testStreamKey,
	}, opt)
	require.NoError(t, err)
	require.True(t, h.done.IsBroken())

	mu.Lock()
	require.Equal(t, []string{http.MethodPatch, http.MethodDelete}, sfuRequests)
	mu.Unlock()
}

func requireNotFound(t *testing.T, err error) {
	t.Helper()
	var perr psrpc.Error
	require.ErrorAs(t, err, &perr)
	require.Equal(t, psrpc.NotFound, perr.Code(), "got %v", err)
}
