package main

import (
	"errors"
	"math"
)

type codec struct {
	encoder string
	ext     string
	bpp     float64           // bits per pixel that look decent at 720p
	presets map[string]string // by -quality
}

var codecs = map[string]codec{
	"h264": {"libx264", ".mp4", 0.050, map[string]string{"fast": "veryfast", "balanced": "medium", "best": "slower"}},
	"h265": {"libx265", ".mp4", 0.034, map[string]string{"fast": "veryfast", "balanced": "medium", "best": "slow"}},
	"av1":  {"libsvtav1", ".mp4", 0.028, map[string]string{"fast": "10", "balanced": "7", "best": "4"}},
	"vp9":  {"libvpx-vp9", ".webm", 0.036, map[string]string{"fast": "5", "balanced": "3", "best": "1"}},
}

const (
	safety       = 0.985 // aim a little under the limit
	minVideoKbps = 20
)

var ladder = []int{2160, 1440, 1080, 720, 540, 480, 360, 240, 144}

type plan struct {
	duration      float64
	videoKbps     float64
	audioKbps     int // 0 = no audio
	mono          bool
	width, height int
	fps           float64 // 0 = leave frame timing alone
}

// clipLength returns how much of the input is kept.
func clipLength(o *options, total float64) (float64, error) {
	if o.from >= total {
		return 0, errors.New("-from is past the end of the video")
	}
	d := total - o.from
	if o.to > 0 {
		d = math.Min(d, o.to-o.from)
	}
	if o.length > 0 {
		d = math.Min(d, o.length)
	}
	return d, nil
}

func pickAudio(o *options, m *media, totalKbps float64, fdk bool) (kbps int, mono bool) {
	if o.mute || m.audioTracks == 0 {
		return 0, false
	}
	switch {
	case o.audio > 0:
		return o.audio, o.voice || o.audio < 24
	case o.voice:
		return 16, true
	case o.music && fdk:
		return 64, false
	case o.music:
		return 128, false
	}
	a := math.Max(16, math.Min(128, totalKbps*0.12))
	if m.audioKbps > 0 {
		a = math.Min(a, math.Max(16, m.audioKbps))
	}
	if fdk {
		return int(a), a < 24
	}
	return int(a), a < 48 // plain AAC-LC needs more bits for stereo
}

// containerBytes estimates muxing overhead.
func containerBytes(duration, fps float64, audio bool) float64 {
	b := 8192 + duration*fps*16
	if audio {
		b += duration * 47 * 8
	}
	return b
}

// makePlan decides bitrates, resolution and frame rate. audioBytes is the real
// size of the encoded audio track.
func makePlan(o *options, m *media, duration, audioBytes float64) (*plan, error) {
	fps := m.fps
	if fps <= 0 {
		fps = 30
	}
	outFPS := fps
	if o.fps > 0 {
		outFPS = math.Min(fps, float64(o.fps))
	} else if o.fps == 0 {
		outFPS = math.Min(fps, 60)
	}

	budget := func(f float64) float64 {
		b := float64(o.limit)*safety - audioBytes - containerBytes(duration, f, audioBytes > 0)
		return b * 8 / 1000 / duration
	}
	kbps := budget(outFPS)

	c := codecs[o.codec]
	height := func(f float64) int { return pickShortSide(o, m, c.bpp, kbps, f) }
	if o.fps == 0 && outFPS > 30 && height(outFPS) < 720 && height(outFPS) < min(m.width, m.height) {
		// smoothness costs too much detail at this bitrate
		outFPS /= math.Ceil(outFPS / 30.5)
		kbps = budget(outFPS)
	}
	if kbps < minVideoKbps {
		return nil, errors.New("too long for this size; trim it with -from/-to, " +
			"use -voice or -mute, or raise -size")
	}

	// more bits than the source has can't add quality
	ceiling := m.videoKbps
	if o.codec == "h264" && (m.codec == "hevc" || m.codec == "av1" || m.codec == "vp9") {
		ceiling *= 1.5
	}
	if ceiling >= minVideoKbps {
		kbps = math.Min(kbps, ceiling)
	}

	p := &plan{duration: duration, videoKbps: kbps}
	p.width, p.height = scaleTo(m.width, m.height, height(outFPS))
	if outFPS < fps-0.01 || m.fps <= 0 {
		p.fps = outFPS
	}
	return p, nil
}

func pickShortSide(o *options, m *media, bpp, kbps, fps float64) int {
	short := min(m.width, m.height)
	switch {
	case o.down >= 100:
		return min(short, int(float64(short)*o.down/float64(m.width)))
	case o.down > 1:
		return int(float64(short) / o.down)
	case o.res > 0:
		return min(short, o.res)
	case o.res < 0:
		return short
	}
	enough := func(side int) bool {
		w, h := scaleTo(m.width, m.height, side)
		pixels := float64(w * h)
		// small pictures need more bits per pixel
		need := bpp * math.Pow(pixels/(1280*720), -0.25)
		return kbps*1000 >= pixels*fps*need
	}
	if enough(short) {
		return short
	}
	for _, side := range ladder {
		if side < short && enough(side) {
			return side
		}
	}
	return min(short, ladder[len(ladder)-1])
}

// scaleTo resizes so the short side matches, with the even sizes codecs need.
func scaleTo(w, h, short int) (int, int) {
	f := float64(short) / float64(min(w, h))
	even := func(n int) int {
		return max(2, int(float64(n)*f/2+0.5)*2)
	}
	return even(w), even(h)
}
