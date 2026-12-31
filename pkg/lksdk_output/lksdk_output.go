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

package lksdk_output

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"go.opentelemetry.io/otel"

	"github.com/livekit/ingress/pkg/errors"
	"github.com/livekit/ingress/pkg/params"
	"github.com/livekit/mediatransportutil/pkg/pacer"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/logger/medialogutils"
	lksdk "github.com/livekit/server-sdk-go/v2"
)

var tracer = otel.Tracer("github.com/livekit/ingress/pkg/lksdk_output")

// publishCodecs lists the codecs the encoder can produce. Without it the SDK
// falls back to the Pion defaults, which offer H.264 42001f ahead of 42e01f.
// The H.264 encoder emits constrained baseline, so advertise 42e01f only.
// The codecs are registered with RTX and the default video feedback, as the
// Pion defaults would be.
var publishCodecs = []livekit.Codec{
	{Mime: webrtc.MimeTypeOpus},
	{Mime: webrtc.MimeTypeVP8},
	{Mime: webrtc.MimeTypeH264, FmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"},
}

const (
	watchdogDeadline = time.Minute
)

type SampleProvider interface {
	QueueLength() int
	Close() error
}
type KeyFrameEmitter interface {
	ForceKeyFrame() error
}

type LocalTrack struct {
	*lksdk.LocalTrack

	w *MediaWatchdog
}

func (s *LocalTrack) WriteSample(sample media.Sample, opts *lksdk.SampleWriteOptions) error {
	s.w.MediaReceived(int64(len(sample.Data)))

	return s.LocalTrack.WriteSample(sample, opts)
}

type RTCPHandler struct {
	k atomic.Pointer[KeyFrameEmitter]
}

func (h *RTCPHandler) HandlePLI() error {
	k := h.k.Load()

	if k != nil {
		return (*k).ForceKeyFrame()
	}

	return nil
}

func (h *RTCPHandler) SetKeyFrameEmitter(k KeyFrameEmitter) {
	h.k.Store(&k)
}

type LKSDKOutput struct {
	logger logger.Logger
	room   *lksdk.Room
	params *params.Params

	errChan       chan error
	trackWatchdog *TrackWatchdog
	mediaWatchdog *MediaWatchdog

	lock    sync.Mutex
	outputs []SampleProvider
}

func NewLKSDKOutput(ctx context.Context, onDisconnected func(), p *params.Params) (*LKSDKOutput, error) {
	_, span := tracer.Start(ctx, "lksdk.NewLKSDKOutput")
	defer span.End()

	log := p.GetLogger()
	if log == nil {
		log = logger.GetLogger()
	}

	s := &LKSDKOutput{
		params:  p,
		errChan: make(chan error, 1),
		logger:  log,
	}

	s.trackWatchdog = NewTrackWatchdog(func() {
		s.logger.Warnw("disconnection from room triggered by watchdog", errors.ErrRoomDisconnectedUnexpectedly)

		select {
		case s.errChan <- errors.ErrRoomDisconnectedUnexpectedly:
		default:
		}

		s.closeOutput()
	}, watchdogDeadline)

	s.mediaWatchdog = NewMediaWatchdog(func() {
		s.logger.Infow("no media received after timeout", errors.ErrSourceNotReady)

		select {
		case s.errChan <- errors.ErrSourceNotReady:
		default:
		}

		s.closeOutput()

		if onDisconnected != nil {
			onDisconnected()
		}

	}, watchdogDeadline)

	cb := lksdk.NewRoomCallback()
	cb.OnDisconnectedWithReason = func(reason lksdk.DisconnectionReason) {
		var err error
		switch reason {
		case lksdk.Failed:
			err = errors.ErrRoomDisconnectedUnexpectedly
		default:
			err = errors.ErrRoomDisconnected
		}

		// Only store first error
		select {
		case s.errChan <- err:
		default:
		}

		s.closeOutput()

		if onDisconnected != nil {
			onDisconnected()
		}
	}

	opts := []lksdk.ConnectOption{
		lksdk.WithAutoSubscribe(false),
		lksdk.WithCodecs(publishCodecs, lksdk.CodecsWithRTX(), lksdk.CodecsWithDefaultVideoFeedback()),
	}

	var br uint32
	if p.VideoEncodingOptions != nil {
		for _, l := range p.VideoEncodingOptions.Layers {
			br += l.Bitrate
		}
	}
	if p.AudioEncodingOptions != nil {
		br += p.AudioEncodingOptions.Bitrate
	}

	if br > 0 {
		// Use 2x the nominal bitrate
		br *= 2

		pf := pacer.NewPacerFactory(
			pacer.LeakyBucketPacer,
			pacer.WithBitrate(int(br)),
			pacer.WithMaxLatency(time.Second),
		)

		opts = append(opts, lksdk.WithPacer(pf))

		p.GetLogger().Infow("enabling pacer", "bitrate", br)
	}

	bypassURLPullProxyForSignaling(p)

	room := lksdk.NewRoom(cb)
	room.SetLogger(medialogutils.NewOverrideLogger(p.GetLogger()))

	err := room.JoinWithToken(p.WsUrl, p.Token, opts...)
	if err != nil {
		s.closeOutput()
		room.Disconnect()
		return nil, err
	}

	// The resourceID may not be available when the token is created
	room.LocalParticipant.SetAttributes(map[string]string{
		livekit.AttrIngressResourceID: p.State.ResourceId,
	})

	s.room = room
	s.logger = p.GetLogger().WithValues("roomID", room.SID())

	s.logger.Infow("connected to room")

	p.SetRoomId(room.SID())

	return s, nil
}

func (s *LKSDKOutput) AddAudioTrack(mimeType string, disableDTX bool, stereo bool) (*LocalTrack, error) {
	opts := &lksdk.TrackPublicationOptions{
		Name:       s.params.Audio.Name,
		Source:     s.params.Audio.Source,
		DisableDTX: disableDTX,
		Stereo:     stereo,
	}

	track, err := lksdk.NewLocalSampleTrack(webrtc.RTPCodecCapability{MimeType: mimeType})
	if err != nil {
		s.logger.Errorw("could not create audio track", err)
		return nil, err
	}

	track.OnBind(func() {
		s.trackWatchdog.TrackBound()
		s.logger.Debugw("audio track bound")
	})

	track.OnUnbind(func() {
		s.trackWatchdog.TrackUnbound()
		s.logger.Debugw("audio track unbound")
	})

	_, err = s.room.LocalParticipant.PublishTrack(track, opts)
	if err != nil {
		s.logger.Errorw("could not publish audio track", err)
		return nil, err
	}

	s.trackWatchdog.TrackAdded()

	wrappedTrack := &LocalTrack{
		LocalTrack: track,
		w:          s.mediaWatchdog,
	}

	return wrappedTrack, nil
}

func (s *LKSDKOutput) AddVideoTrack(layers []*livekit.VideoLayer, mimeType string) ([]*LocalTrack, []*RTCPHandler, error) {
	opts := &lksdk.TrackPublicationOptions{
		Name:        s.params.Video.Name,
		Source:      s.params.Video.Source,
		VideoWidth:  int(layers[0].Width),
		VideoHeight: int(layers[0].Height),
	}

	var err error

	tracks := make([]*lksdk.LocalTrack, 0)
	rtcpHandlers := make([]*RTCPHandler, 0)
	for _, layer := range layers {
		rtcpHandler := &RTCPHandler{}
		rtcpHandlers = append(rtcpHandlers, rtcpHandler)

		onRTCP := func(pkt rtcp.Packet) {
			switch pkt.(type) {
			case *rtcp.PictureLossIndication:
				if err := rtcpHandler.HandlePLI(); err != nil {
					s.logger.Errorw("could not force key frame", err)
				}
			}
		}
		track, err := lksdk.NewLocalSampleTrack(webrtc.RTPCodecCapability{
			MimeType: mimeType,
		},
			lksdk.WithRTCPHandler(onRTCP), lksdk.WithSimulcast(s.params.IngressId, layer))
		if err != nil {
			s.logger.Errorw("could not create video track", err)
			return nil, nil, err
		}

		localLayer := layer
		track.OnBind(func() {
			s.trackWatchdog.TrackBound()
			s.logger.Debugw("video track bound", "layer", localLayer.Quality.String())
		})
		track.OnUnbind(func() {
			s.trackWatchdog.TrackUnbound()
			s.logger.Debugw("video track unbound", "layer", localLayer.Quality.String())
		})

		tracks = append(tracks, track)
	}

	_, err = s.room.LocalParticipant.PublishSimulcastTrack(tracks, opts)
	if err != nil {
		s.logger.Errorw("could not publish video track", err)
		return nil, nil, err
	}

	for range tracks {
		s.trackWatchdog.TrackAdded()
	}

	s.logger.Debugw("published video track")

	wrappedTracks := make([]*LocalTrack, 0)
	for _, track := range tracks {
		wrappedTracks = append(wrappedTracks, &LocalTrack{
			LocalTrack: track,
			w:          s.mediaWatchdog,
		})
	}

	return wrappedTracks, rtcpHandlers, nil
}

func (s *LKSDKOutput) AddOutputs(o ...SampleProvider) {
	s.lock.Lock()
	s.outputs = append(s.outputs, o...)
	s.lock.Unlock()
}

func (s *LKSDKOutput) GetOutputs() []SampleProvider {
	s.lock.Lock()
	ret := make([]SampleProvider, len(s.outputs))
	copy(ret, s.outputs)
	s.lock.Unlock()

	return ret
}

func (s *LKSDKOutput) closeOutput() {
	s.logger.Debugw("disconnecting from room")

	s.lock.Lock()
	defer s.lock.Unlock()

	for _, o := range s.outputs {
		o.Close()
	}
	// only close the outputs once
	s.outputs = nil

	if s.trackWatchdog != nil {
		s.trackWatchdog.Stop()
	}

	if s.mediaWatchdog != nil {
		s.mediaWatchdog.Stop()
	}

	if s.room != nil {
		s.room.Disconnect()
	}
}

func (s *LKSDKOutput) UpdateLocalParticipantAttributes(attributes map[string]string) {
	s.room.LocalParticipant.SetAttributes(attributes)
}

func (s *LKSDKOutput) Close() error {
	s.closeOutput()

	var err error
	select {
	case err = <-s.errChan:
	default:
	}

	return err
}

// The URL pull proxy environment is for source fetches. The SDK dials signaling with
// websocket.DefaultDialer and validates with http.DefaultClient, which both read it.
func bypassURLPullProxyForSignaling(p *params.Params) {
	if !p.UsesURLPullProxy() {
		return
	}
	websocket.DefaultDialer.Proxy = nil
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		t.Proxy = nil
	}
}
