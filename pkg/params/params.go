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

package params

import (
	"context"
	"crypto/subtle"
	"fmt"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/ingress"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	protoutils "github.com/livekit/protocol/utils"
	"github.com/livekit/psrpc"

	"github.com/livekit/ingress/pkg/config"
	"github.com/livekit/ingress/pkg/errors"
	"github.com/livekit/ingress/pkg/ipc"
	"github.com/livekit/ingress/pkg/types"
	"github.com/livekit/ingress/pkg/utils"
)

type Params struct {
	stateLock     sync.Mutex
	stateNotifier utils.StateNotifier

	*livekit.IngressInfo
	*config.Config

	// extra state
	err error

	logger logger.Logger

	AudioEncodingOptions *livekit.IngressAudioEncodingOptions
	VideoEncodingOptions *livekit.IngressVideoEncodingOptions
	Live                 bool

	// connection info
	WsUrl     string
	Token     string
	ProjectID string

	// extra logging fields
	LoggingFields map[string]string

	// relay info
	RelayUrl   string
	RelayToken string
	TmpDir     string

	FeatureFlags map[string]string

	// Input type specific private parameters
	ExtraParams any
}

type WhipExtraParams struct {
	MimeTypes map[types.StreamKind]string `json:"mime_types"`
}

func InitLogger(conf *config.Config, info *livekit.IngressInfo, loggingFields map[string]string) error {
	fields := getLoggerFields(info, loggingFields)

	err := conf.InitLogger(fields...)
	if err != nil {
		return err
	}

	return nil
}

func GetTmpDir(info *livekit.IngressInfo) string {
	return path.Join(os.TempDir(), info.State.ResourceId)
}

//nolint:revive // TODO(milos): reduce argument count
func GetParams(ctx context.Context, stateNotifier utils.StateNotifier, conf *config.Config, info *livekit.IngressInfo, wsUrl, token, projectID, relayToken string, featureFlags map[string]string, loggingFields map[string]string, ep any) (*Params, error) {
	var err error

	// The state should have been created by the service, before launching the hander, but be defensive here.
	if info.State == nil || info.State.ResourceId == "" {
		return nil, errors.ErrMissingResourceId
	}

	relayUrl := ""
	switch info.InputType {
	case livekit.IngressInput_RTMP_INPUT:
		relayUrl = getRTMPRelayUrl(conf, info.State.ResourceId)
	case livekit.IngressInput_WHIP_INPUT:
		relayUrl = getWHIPRelayUrlPrefix(conf, info.State.ResourceId)
	}

	if relayToken == "" {
		relayToken = protoutils.NewGuid("")
	}

	l := logger.GetLogger().WithValues(getLoggerFields(info, loggingFields)...)

	tmpDir := GetTmpDir(info)

	err = ingress.Validate(info)
	if err != nil {
		return nil, err
	}

	infoCopy := protoutils.CloneProto(info)

	infoCopy.State.Status = livekit.IngressState_ENDPOINT_BUFFERING
	if infoCopy.State.StartedAt == 0 {
		infoCopy.State.StartedAt = time.Now().UnixNano()
	}

	if infoCopy.Audio == nil {
		infoCopy.Audio = &livekit.IngressAudioOptions{}
	}

	if infoCopy.Video == nil {
		infoCopy.Video = &livekit.IngressVideoOptions{}
	}

	audioEncodingOptions, err := getAudioEncodingOptions(infoCopy.Audio)
	if err != nil {
		return nil, err
	}

	videoEncodingOptions, err := getVideoEncodingOptions(infoCopy.Video)
	if err != nil {
		return nil, err
	}

	UpdateTranscodingEnabled(infoCopy)

	if token == "" {
		token, err = ingress.BuildIngressToken(conf.ApiKey, conf.ApiSecret, info.RoomName, info.ParticipantIdentity, info.ParticipantName, info.ParticipantMetadata, info.IngressId)
		if err != nil {
			return nil, err
		}
	}

	p := &Params{
		stateNotifier:        stateNotifier,
		IngressInfo:          infoCopy,
		logger:               l,
		Config:               conf,
		AudioEncodingOptions: audioEncodingOptions,
		VideoEncodingOptions: videoEncodingOptions,
		Live:                 getLive(info),
		Token:                token,
		WsUrl:                wsUrl,
		ProjectID:            projectID,
		RelayToken:           relayToken,
		LoggingFields:        loggingFields,
		RelayUrl:             relayUrl,
		TmpDir:               tmpDir,
		FeatureFlags:         featureFlags,
		ExtraParams:          ep,
	}

	return p, nil
}

func UpdateTranscodingEnabled(info *livekit.IngressInfo) {
	if info.EnableTranscoding != nil {
		return
	}

	// Backward compatibility. This is an ingress created before the EnableTranscoding field was added.
	// Default to enabling transcoding for WHIP
	switch info.InputType {
	case livekit.IngressInput_WHIP_INPUT:
		b := !info.BypassTranscoding //nolint:staticcheck // backward compat with deprecated field
		info.EnableTranscoding = &b
	default:
		t := true
		info.EnableTranscoding = &t
	}
}

func getLive(info *livekit.IngressInfo) bool {
	switch info.InputType {
	case livekit.IngressInput_URL_INPUT:
		return !strings.HasPrefix(info.Url, "http://") && !strings.HasPrefix(info.Url, "https://")
	default:
		// TODO RTMP and WHIP should use the live mode but more work is needed on the pipeline sample timestamp fugding/dropping to avoid A/V sync issues
		return false
	}
}

func getLoggerFields(info *livekit.IngressInfo, loggingFields map[string]string) []interface{} {
	fields := []interface{}{"ingressID", info.IngressId, "resourceID", info.State.ResourceId, "room", info.RoomName, "participant", info.ParticipantIdentity}
	for k, v := range loggingFields {
		fields = append(fields, k, v)
	}

	return fields
}

func getRTMPRelayUrl(conf *config.Config, resourceId string) string {
	return fmt.Sprintf("http://localhost:%d/rtmp/%s", conf.HTTPRelayPort, resourceId)
}

func getWHIPRelayUrlPrefix(conf *config.Config, resourceId string) string {
	return fmt.Sprintf("http://localhost:%d/whip/%s", conf.HTTPRelayPort, resourceId)
}

func getAudioEncodingOptions(options *livekit.IngressAudioOptions) (*livekit.IngressAudioEncodingOptions, error) {
	switch o := options.EncodingOptions.(type) {
	case nil:
		// default preset
		return getOptionsForAudioPreset(livekit.IngressAudioEncodingPreset_OPUS_STEREO_96KBPS)
	case *livekit.IngressAudioOptions_Preset:
		return getOptionsForAudioPreset(o.Preset)
	case *livekit.IngressAudioOptions_Options:
		return populateAudioEncodingOptionsDefaults(o.Options)
	default:
		return nil, errors.ErrInvalidAudioOptions
	}
}

func populateAudioEncodingOptionsDefaults(options *livekit.IngressAudioEncodingOptions) (*livekit.IngressAudioEncodingOptions, error) {
	o := protoutils.CloneProto(options)

	// Use Opus by default
	if o.AudioCodec == livekit.AudioCodec_DEFAULT_AC {
		o.AudioCodec = livekit.AudioCodec_OPUS
	}

	// Stereo by default
	if o.Channels == 0 {
		o.Channels = 2
	}

	// Default bitrate, depends on channel count
	if o.Bitrate == 0 {
		switch o.Channels {
		case 1:
			o.Bitrate = 64000
		default:
			o.Bitrate = 96000
		}
	}

	// DTX enabled by default

	return o, nil
}

func getVideoEncodingOptions(options *livekit.IngressVideoOptions) (*livekit.IngressVideoEncodingOptions, error) {
	switch o := options.EncodingOptions.(type) {
	case nil:
		// default preset
		return getOptionsForVideoPreset(livekit.IngressVideoEncodingPreset_H264_720P_30FPS_3_LAYERS)
	case *livekit.IngressVideoOptions_Preset:
		return getOptionsForVideoPreset(o.Preset)
	case *livekit.IngressVideoOptions_Options:
		return populateVideoEncodingOptionsDefaults(o.Options)
	default:
		return nil, errors.ErrInvalidVideoOptions
	}
}

func populateVideoEncodingOptionsDefaults(options *livekit.IngressVideoEncodingOptions) (*livekit.IngressVideoEncodingOptions, error) {
	o := protoutils.CloneProto(options)

	// Use Opus by default
	if o.VideoCodec == livekit.VideoCodec_DEFAULT_VC {
		o.VideoCodec = livekit.VideoCodec_H264_BASELINE
	}

	if o.FrameRate <= 0 {
		o.FrameRate = refFramerate
	}

	if len(o.Layers) == 0 {
		o.Layers = computeVideoLayers(&livekit.VideoLayer{
			Quality: livekit.VideoQuality_HIGH,
			Width:   1280,
			Height:  720,
			Bitrate: 1_700_000,
		}, 3)
	} else {
		for _, layer := range o.Layers {
			if layer.Bitrate == 0 {
				layer.Bitrate = getBitrateForParams(refBitrate, refWidth, refHeight, refFramerate,
					layer.Width, layer.Height, o.FrameRate)
			}
		}
	}

	return o, nil
}

func (p *Params) CopyInfo() *livekit.IngressInfo {
	p.stateLock.Lock()
	defer p.stateLock.Unlock()

	info := protoutils.CloneProto(p.IngressInfo)
	if info.State != nil && p.err != nil {
		info.State.Error = p.err.Error()
	}

	return info
}

func (p *Params) StreamKeyMatches(streamKey string) bool {
	if p.StreamKey == "" || streamKey == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(p.StreamKey), []byte(streamKey)) == 1
}

// SetExtraParams - useful in some paths where the extanded params are not known at creation time
func (p *Params) SetExtraParams(ep any) {
	p.ExtraParams = ep
}

func (p *Params) SetStatus(status livekit.IngressState_Status, err error) {
	p.stateLock.Lock()
	defer p.stateLock.Unlock()

	p.State.Status = status
	// Always return the first error
	if p.err == nil {
		p.err = err
	}

	switch status {
	case livekit.IngressState_ENDPOINT_COMPLETE,
		livekit.IngressState_ENDPOINT_INACTIVE,
		livekit.IngressState_ENDPOINT_ERROR:
		if p.State.EndedAt == 0 {
			p.State.EndedAt = time.Now().UnixNano()
		}
	}
}

func (p *Params) SetRoomId(roomId string) {
	p.stateLock.Lock()
	defer p.stateLock.Unlock()

	p.State.RoomId = roomId
}

func (p *Params) SetInputAudioState(ctx context.Context, audioState *livekit.InputAudioState, sendUpdateIfModified bool, overrideBitrate bool) {
	p.stateLock.Lock()
	modified := false

	if !overrideBitrate && audioState != nil && p.State.Audio != nil {
		audioState.AverageBitrate = p.State.Audio.AverageBitrate
	}

	mimeTypeChanged := p.State.Audio.GetMimeType() != audioState.GetMimeType()

	if !proto.Equal(audioState, p.State.Audio) {
		modified = true
		p.State.Audio = audioState
	}
	p.stateLock.Unlock()

	if mimeTypeChanged {
		p.logger.Infow("source audio mime type changed", "mimeType", audioState.GetMimeType())
	}

	if modified && sendUpdateIfModified {
		p.SendStateUpdate(ctx)
	}
}

func (p *Params) SetInputVideoState(ctx context.Context, videoState *livekit.InputVideoState, sendUpdateIfModified bool, overrideBitrate bool) {
	p.stateLock.Lock()
	modified := false

	if !overrideBitrate && videoState != nil && p.State.Video != nil {
		videoState.AverageBitrate = p.State.Video.AverageBitrate
	}

	mimeTypeChanged := p.State.Video.GetMimeType() != videoState.GetMimeType()

	if !proto.Equal(videoState, p.State.Video) {
		modified = true
		p.State.Video = videoState
	}
	p.stateLock.Unlock()

	if mimeTypeChanged {
		p.logger.Infow("source video mime type changed", "mimeType", videoState.GetMimeType())
	}

	if modified && sendUpdateIfModified {
		p.SendStateUpdate(ctx)
	}
}

func (p *Params) SetInputAudioStats(st *ipc.TrackStats) {
	p.stateLock.Lock()

	if p.State.Audio == nil {
		p.State.Audio = &livekit.InputAudioState{}
	}

	p.State.Audio.AverageBitrate = st.AverageBitrate

	p.stateLock.Unlock()
}

func (p *Params) SetInputVideoStats(st *ipc.TrackStats) {
	p.stateLock.Lock()

	if p.State.Video == nil {
		p.State.Video = &livekit.InputVideoState{}
	}

	p.State.Video.AverageBitrate = st.AverageBitrate

	p.stateLock.Unlock()
}

func (p *Params) SendStateUpdate(ctx context.Context) {
	info := p.CopyInfo()

	info.State.UpdatedAt = time.Now().UnixNano()

	err := p.stateNotifier.UpdateIngressState(ctx, p.ProjectID, info)
	if err != nil {
		code, _ := psrpc.GetErrorCode(err)
		if code != psrpc.NotFound {
			// Ingress was deleted
			p.logger.Errorw("failed to send update", err)
		}
	}
}

func (p *Params) GetLogger() logger.Logger {
	return p.logger
}

func CopyRedactedIngressInfo(info *livekit.IngressInfo) *livekit.IngressInfo {
	infoCopy := protoutils.CloneProto(info)

	infoCopy.StreamKey = protoutils.RedactIdentifier(infoCopy.StreamKey)

	return infoCopy
}

// UsesURLPullProxy reports whether this is an http(s) URL pull that fetches through URLPullProxy.
func (p *Params) UsesURLPullProxy() bool {
	if p.Config == nil || p.URLPullProxy == "" || p.IngressInfo == nil || p.InputType != livekit.IngressInput_URL_INPUT {
		return false
	}
	return strings.HasPrefix(p.Url, "http://") || strings.HasPrefix(p.Url, "https://")
}

// URLPullProxyEnv returns the proxy environment for an http(s) URL pull handler process.
// hlsdemux2 takes its proxy only from these variables. no_proxy stays empty because its
// entries also match subdomains, which would let a source URL bypass the proxy.
func (p *Params) URLPullProxyEnv() []string {
	if !p.UsesURLPullProxy() {
		return nil
	}

	env := make([]string, 0, 7)
	for _, k := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY"} {
		env = append(env, k+"="+p.URLPullProxy)
	}
	// GLib prefers a resolver that ignores http_proxy when XDG_CURRENT_DESKTOP includes GNOME.
	return append(env, "no_proxy=", "NO_PROXY=", "GIO_USE_PROXY_RESOLVER=libproxy")
}
