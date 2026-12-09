// Copyright 2023 LiveKit, Inc.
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
	"io"
	"strings"
	"sync"
	"time"

	"github.com/pion/dtls/v4/pkg/crypto/elliptic"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"

	"go.opentelemetry.io/otel"

	"github.com/livekit/mediatransportutil/pkg/rtcconfig"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/logger/pionlogger"
	putils "github.com/livekit/protocol/utils"
	"github.com/livekit/psrpc"
	"github.com/livekit/server-sdk-go/v2/pkg/synchronizer"

	"github.com/livekit/ingress/pkg/errors"
	"github.com/livekit/ingress/pkg/params"
	"github.com/livekit/ingress/pkg/stats"
	"github.com/livekit/ingress/pkg/types"
)

const (
	whipIdentity = "WHIPIngress"

	dtlsRetransmissionInterval = 100 * time.Millisecond
	maxRetryCount              = 3
)

var tracer = otel.Tracer("github.com/livekit/ingress/pkg/whip")

var (
	ignoredLogPrefixes = map[string][]string{
		"ice": {
			"Failed to ping without candidate pairs",
		},
	}
)

type WhipTrackHandler interface {
	Start(onDone func(err error)) (err error)
	Close()
	SetMediaTrackStatsGatherer(g *stats.LocalMediaStatsGatherer)
}

type whipHandler struct {
	logger logger.Logger
	params *params.Params

	rtcConfig          *rtcconfig.WebRTCConfig
	pc                 *webrtc.PeerConnection
	sync               *synchronizer.Synchronizer
	stats              *stats.LocalMediaStatsGatherer
	expectedTrackCount int
	closeOnce          sync.Once

	trackLock       sync.Mutex
	simulcastLayers []string
	trackHandlers   map[types.StreamKind]WhipTrackHandler
	trackAddedChan  chan *webrtc.TrackRemote
}

func newWHIPHandler(p *params.Params, webRTCConfig *rtcconfig.WebRTCConfig) *whipHandler {
	// Copy the rtc conf to allow modifying to to match the request
	rtcConfCopy := *webRTCConfig

	h := &whipHandler{
		rtcConfig:     &rtcConfCopy,
		params:        p,
		logger:        p.GetLogger(),
		sync:          synchronizer.NewSynchronizer(nil),
		trackHandlers: make(map[types.StreamKind]WhipTrackHandler),
	}

	return h
}

func (h *whipHandler) Init(ctx context.Context, sdpOffer string) (*WHIPInitResponse, error) {
	var err error

	offer := &webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  sdpOffer,
	}

	parsedOffer, err := offer.Unmarshal()
	if err != nil {
		return nil, err
	}

	h.updateSettings(isDTLSServerForOffer(parsedOffer))

	h.expectedTrackCount, err = h.validateOfferAndGetExpectedTrackCount(parsedOffer)
	if err != nil {
		return nil, err
	}

	if len(h.simulcastLayers) != 0 {
		return nil, errors.ErrSimulcastTranscode
	}

	h.trackAddedChan = make(chan *webrtc.TrackRemote, h.expectedTrackCount)

	m, err := newMediaEngine()
	if err != nil {
		return nil, err
	}

	// Create a InterceptorRegistry. This is the user configurable RTP/RTCP Pipeline.
	// This provides NACKs, RTCP Reports and other features. If you use `webrtc.NewPeerConnection`
	// this is enabled by default. If you are manually managing You MUST create a InterceptorRegistry
	// for each PeerConnection.
	i := &interceptor.Registry{}

	// Use the default set of Interceptors
	if err := webrtc.RegisterDefaultInterceptors(m, i); err != nil {
		return nil, err
	}

	// Create the API object with the MediaEngine
	api := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(h.rtcConfig.SettingEngine), webrtc.WithInterceptorRegistry(i))
	h.pc, err = h.createPeerConnection(api)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			h.pc.Close()
		}
	}()

	sdpAnswer, err := h.getSDPAnswer(ctx, offer)
	if err != nil {
		return nil, err
	}

	return &WHIPInitResponse{SDPAnswer: sdpAnswer}, nil
}

func (h *whipHandler) Start(ctx context.Context) (map[types.StreamKind]string, error) {
	var trackCount int
	mimeTypes := make(map[types.StreamKind]string)

loop:
	for {
		select {
		case <-ctx.Done():
			return nil, errors.ErrSourceNotReady
		case track := <-h.trackAddedChan:
			mimeTypes[streamKindFromCodecType(track.Kind())] = track.Codec().MimeType

			trackCount++
			if trackCount == h.expectedTrackCount {
				break loop
			}
		}
	}

	h.trackLock.Lock()
	defer h.trackLock.Unlock()

	return mimeTypes, nil
}

func (h *whipHandler) SetMediaStatsGatherer(st *stats.LocalMediaStatsGatherer) {
	h.trackLock.Lock()
	defer h.trackLock.Unlock()
	h.stats = st

	for _, th := range h.trackHandlers {
		th.SetMediaTrackStatsGatherer(st)
	}
}

func (h *whipHandler) Close() {
	if h.pc != nil {
		h.pc.Close()
	}
}

func (h *whipHandler) WaitForSessionEnd(ctx context.Context) error {
	defer func() {
		h.logger.Infow("closing peer connection")
		h.pc.Close()
	}()

	var err error
	for retryCount := 0; retryCount < maxRetryCount; retryCount++ {
		err = h.runSession(ctx)

		var retrError errors.RetryableError
		if err == nil || !errors.As(err, &retrError) {
			return err
		}

		h.logger.Infow("whip session failed with retryable error", "error", err)
	}

	return err
}

func (h *whipHandler) AssociateRelay(kind types.StreamKind, token string, w io.WriteCloser) error {
	h.trackLock.Lock()
	defer h.trackLock.Unlock()

	if token != h.params.RelayToken {
		return errors.ErrInvalidRelayToken
	}

	t, ok := h.trackHandlers[kind]
	if !ok {
		h.logger.Errorw("track handler not found", nil)
		return errors.ErrIngressNotFound
	}

	th, ok := t.(*RelayWhipTrackHandler)
	if !ok {
		h.logger.Errorw("failed type assertion on track handler", nil)
		return errors.ErrIngressNotFound
	}

	err := th.SetWriter(w)
	if err != nil {
		return err
	}

	return nil
}

func (h *whipHandler) DissociateRelay(kind types.StreamKind) {
	h.trackLock.Lock()
	defer h.trackLock.Unlock()

	t, ok := h.trackHandlers[kind]
	if !ok {
		return
	}

	th, ok := t.(*RelayWhipTrackHandler)
	if !ok {
		h.logger.Errorw("failed type assertion on track handler", nil)
		return
	}

	err := th.SetWriter(nil)
	if err != nil {
		return
	}
}

func (h *whipHandler) updateSettings(isDTLSServer bool) {
	se := &h.rtcConfig.SettingEngine

	// Offer the post-quantum hybrid X25519MLKEM768 (DTLS 1.3 only) alongside the classic curves.
	// As the DTLS server, the first curve in our list that the client supports is selected,
	// so X25519MLKEM768 must lead for it to be used. As the DTLS client, the first curve decides
	// the ClientHello key share; keep X25519 there, as an X25519MLKEM768 share fragments the
	// ClientHello, which some DTLS servers reject. P384 is preferred over P256 to improve
	// connectivity (https://github.com/pion/dtls/pull/474).
	if isDTLSServer {
		se.SetDTLSEllipticCurves(elliptic.X25519MLKEM768, elliptic.X25519, elliptic.P384, elliptic.P256)
	} else {
		se.SetDTLSEllipticCurves(elliptic.X25519, elliptic.X25519MLKEM768, elliptic.P384, elliptic.P256)
	}

	//
	// Disable SRTP replay protection (https://datatracker.ietf.org/doc/html/rfc3711#page-15).
	// Needed due to lack of RTX stream support in Pion.
	//
	// When clients probe for bandwidth, there are several possible approaches
	//   1. Use padding packet (Chrome uses this)
	//   2. Use an older packet (Firefox uses this)
	// Typically, these are sent over the RTX stream and hence SRTP replay protection will not
	// trigger. As Pion does not support RTX, when firefox uses older packet for probing, they
	// trigger the replay protection.
	//
	// That results in two issues
	//   - Firefox bandwidth probing is not successful
	//   - Pion runs out of read buffer capacity - this potentially looks like a Pion issue
	//
	// NOTE: It is not required to disable RTCP replay protection, but doing it to be symmetric.
	//
	se.DisableSRTPReplayProtection(true)
	se.DisableSRTCPReplayProtection(true)
	se.SetDTLSRetransmissionInterval(dtlsRetransmissionInterval)

	o := pionlogger.WithPrefixFilter(pionlogger.NewPrefixFilter(ignoredLogPrefixes))

	se.LoggerFactory = pionlogger.NewLoggerFactory(h.logger, o)
}

func (h *whipHandler) createPeerConnection(api *webrtc.API) (*webrtc.PeerConnection, error) {
	// Create a new RTCPeerConnection
	pc, err := api.NewPeerConnection(h.rtcConfig.Configuration)
	if err != nil {
		return nil, err
	}

	// Accept one audio and one video track incoming
	for _, typ := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := pc.AddTransceiverFromKind(typ, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			return nil, err
		}
	}

	pc.OnTrack(h.addTrack)

	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		h.logger.Infow("Peer Connection State changed", "state", state.String())

		if state >= webrtc.PeerConnectionStateFailed {
			h.closeOnce.Do(func() {
				h.sync.End()

				h.closeTrackHandlers()
			})
		}
	})

	return pc, nil
}

func (h *whipHandler) getSDPAnswer(ctx context.Context, offer *webrtc.SessionDescription) (string, error) {
	// Set the remote SessionDescription
	err := h.pc.SetRemoteDescription(*offer)
	if err != nil {
		return "", err
	}

	// Create an answer
	answer, err := h.pc.CreateAnswer(nil)
	if err != nil {
		return "", err
	}

	// Create channel that is blocked until ICE Gathering is complete
	gatherComplete := webrtc.GatheringCompletePromise(h.pc)

	// Sets the LocalDescription, and starts our UDP listeners
	if err = h.pc.SetLocalDescription(answer); err != nil {
		return "", err
	}

	select {
	case <-gatherComplete:
		// success
	case <-ctx.Done():
		return "", psrpc.NewErrorf(psrpc.DeadlineExceeded, "timed out while waiting for ICE candidate gathering")
	}

	parsedAnswer, err := h.pc.LocalDescription().Unmarshal()
	if err != nil {
		return "", err
	}
	for _, m := range parsedAnswer.MediaDescriptions {
		// Pion puts a media description with fmt = 0 and no attributes for unsupported codecs
		if len(m.Attributes) == 0 {
			h.logger.Infow("unsupported codec in SDP offer")
			return "", errors.ErrUnsupportedDecodeFormat
		}
	}

	sdpAnswer := h.pc.LocalDescription().SDP

	return sdpAnswer, nil
}

func (h *whipHandler) addTrack(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
	kind := streamKindFromCodecType(track.Kind())
	logger := h.logger.WithValues("trackID", track.ID(), "kind", kind)

	logger.Infow("track has started", "type", track.PayloadType(), "codec", track.Codec().MimeType)

	h.trackLock.Lock()
	defer h.trackLock.Unlock()

	var th WhipTrackHandler
	var err error

	sync := h.sync.AddTrack(track, whipIdentity)

	th, err = NewRelayWhipTrackHandler(logger, track, sync, receiver, h.writePLI, h.sync.OnRTCP)
	if err != nil {
		logger.Warnw("failed creating relay whip track handler", err)
		return
	}
	h.trackHandlers[kind] = th

	select {
	case h.trackAddedChan <- track:
	default:
		logger.Warnw("failed notifying of new track", errors.New("channel full"))
	}
}

func (h *whipHandler) writePLI(ssrc webrtc.SSRC) {
	h.logger.Debugw("sending PLI request", "ssrc", ssrc)
	pli := []rtcp.Packet{
		&rtcp.PictureLossIndication{SenderSSRC: uint32(ssrc), MediaSSRC: uint32(ssrc)},
	}
	err := h.pc.WriteRTCP(pli)
	if err != nil {
		h.logger.Warnw("failed writing PLI", err, "ssrc", ssrc)
	}
}

func (h *whipHandler) runSession(ctx context.Context) error {
	var err error

	result := make(chan error, 1)

	h.trackLock.Lock()
	for kind, th := range h.trackHandlers {
		err := th.Start(func(err error) {
			h.logger.Infow("track handler done", "error", err, "kind", kind)
			// cancel all remaining track handlers
			h.closeTrackHandlers()

			result <- err
		})
		if err != nil {
			return err
		}
	}
	h.trackLock.Unlock()

	var trackDoneCount int
	var errs putils.ErrArray

loop:
	for {
		select {
		case <-ctx.Done():
			return errors.ErrSourceNotReady
		case resErr := <-result:
			trackDoneCount++
			if resErr != nil {
				errs.AppendErr(resErr)
			}
			if trackDoneCount == h.expectedTrackCount {
				err = errs.ToError()
				break loop
			}
		}
	}

	return err
}

func (h *whipHandler) closeTrackHandlers() {
	h.trackLock.Lock()
	defer h.trackLock.Unlock()

	for _, th := range h.trackHandlers {
		th.Close()
	}
}

// isDTLSServerForOffer reports whether answering this offer makes us the DTLS server.
// Like pion, it decides from the first setup attribute: we only take the server role
// when the offerer asks to be the DTLS client (setup:active); for actpass, pion answers
// as the DTLS client.
func isDTLSServerForOffer(offer *sdp.SessionDescription) bool {
	for _, m := range offer.MediaDescriptions {
		if setup, ok := m.Attribute(sdp.AttrKeyConnectionSetup); ok {
			return setup == sdp.ConnectionRoleActive.String()
		}
	}

	return false
}

func (h *whipHandler) validateOfferAndGetExpectedTrackCount(parsed *sdp.SessionDescription) (int, error) {
	audioCount, videoCount := 0, 0

	for _, m := range parsed.MediaDescriptions {
		if types.StreamKind(m.MediaName.Media) == types.Audio {
			// Duplicate track for a given type. Forbidden by the RFC
			if audioCount != 0 {
				return 0, errors.ErrDuplicateTrack
			}

			audioCount++

		} else if types.StreamKind(m.MediaName.Media) == types.Video {
			// Duplicate track for a given type. Forbidden by the RFC
			if videoCount != 0 {
				return 0, errors.ErrDuplicateTrack
			}

			for _, a := range m.Attributes {
				if a.Key == "simulcast" {
					spaceSplit := strings.Split(a.Value, " ")
					if len(spaceSplit) != 2 || spaceSplit[0] != "send" {
						return 0, errors.ErrInvalidSimulcast
					}

					layersSplit := strings.Split(spaceSplit[1], ";")
					if len(layersSplit) != 2 && len(layersSplit) != 3 {
						return 0, errors.ErrInvalidSimulcast
					}

					h.simulcastLayers = layersSplit
					videoCount += len(h.simulcastLayers)
				}
			}

			// No Simulcast
			if videoCount == 0 {
				videoCount++
			}
		}
	}

	return audioCount + videoCount, nil
}

func streamKindFromCodecType(typ webrtc.RTPCodecType) types.StreamKind {
	switch typ {
	case webrtc.RTPCodecTypeAudio:
		return types.Audio
	case webrtc.RTPCodecTypeVideo:
		return types.Video
	default:
		return types.Unknown
	}
}

func newMediaEngine() (*webrtc.MediaEngine, error) {
	m := &webrtc.MediaEngine{}

	for _, codec := range []webrtc.RTPCodecParameters{
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMA, ClockRate: 8000},
			PayloadType:        8,
		},
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1", RTCPFeedback: nil},
			PayloadType:        111,
		},
	} {
		if err := m.RegisterCodec(codec, webrtc.RTPCodecTypeAudio); err != nil {
			return nil, err
		}
	}

	videoRTCPFeedback := []webrtc.RTCPFeedback{{Type: "goog-remb", Parameter: ""}, {Type: "ccm", Parameter: "fir"}, {Type: "nack", Parameter: ""}, {Type: "nack", Parameter: "pli"}}

	for _, codec := range []webrtc.RTPCodecParameters{
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000, RTCPFeedback: videoRTCPFeedback},
			PayloadType:        96,
		},
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f", RTCPFeedback: videoRTCPFeedback},
			PayloadType:        102,
		},
	} {
		if err := m.RegisterCodec(codec, webrtc.RTPCodecTypeVideo); err != nil {
			return nil, err
		}
	}

	if err := m.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: sdp.SDESMidURI}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}

	if err := m.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: sdp.SDESRTPStreamIDURI}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}

	return m, nil
}
