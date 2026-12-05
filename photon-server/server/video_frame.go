package main

const (
	// VideoFlagKeyframe marks an IDR NAL (bit 0).
	VideoFlagKeyframe uint8 = 1 << 0
	// VideoFlagConfig marks an SPS or PPS NAL (bit 1).
	VideoFlagConfig uint8 = 1 << 1

	// Catch up a long camera GOP (2–8 s at 30 fps) without falling back to
	// the same IDR. The old 45-NAL cap rewound every real-camera GOP.
	videoLiveMaxLag = 240
	// Live subscribe may seed one recent IDR. Older keyframes are leftover
	// synth or a previous session and must not start the live tail.
	videoLiveKeyframeFreshMs = 2500
)

// VideoFrame is one NAL unit of the video stream as the protocol v2 pusher
// sends it: a timestamp, the NAL flags, and the Annex-B payload.
type VideoFrame struct {
	TimestampMs uint64
	Flags       uint8
	Payload     []byte
}

func (f VideoFrame) IsKeyframe() bool { return f.Flags&VideoFlagKeyframe != 0 }
func (f VideoFrame) IsConfig() bool   { return f.Flags&VideoFlagConfig != 0 }
