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

package gstutil

import "github.com/go-gst/go-gst/pkg/gst"

// ProbeWritableBuffer returns the buffer a pad probe is called with, made writable, or nil
// when the probe is not for a buffer. A shared buffer is copied, and the copy replaces it in
// the probe info. The buffer is only valid until the probe returns.
func ProbeWritableBuffer(info *gst.PadProbeInfo) *gst.Buffer {
	buffer := info.GetBuffer()
	if buffer == nil || buffer.IsWritable() {
		return buffer
	}
	info.SetBuffer(buffer.Copy())
	return info.GetBuffer()
}
