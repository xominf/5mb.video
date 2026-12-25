package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

type media struct {
	path          string
	size          int64
	duration      float64 // seconds
	videoIndex    int
	codec         string
	width, height int     // as displayed, after rotation
	fps           float64 // 0 = unknown
	videoKbps     float64 // 0 = unknown
	hdr           bool
	audioTracks   int
	audioCodec    string  // first track
	audioKbps     float64 // first track, 0 = unknown
}

func probe(ctx context.Context, path string) (*media, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, errors.New("file not found or not readable")
	}
	if info.IsDir() {
		return nil, errors.New("is a directory")
	}
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-of", "json",
		"-show_format", "-show_streams", "file:"+path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe can't read it: %s", lastLines(stderr.String(), 3))
	}
	m, err := parseProbe(out)
	if err != nil {
		return nil, err
	}
	m.path, m.size = path, info.Size()

	if m.duration <= 0 {
		// browser recordings often lack a duration, so read through the packets
		m.duration, err = ffmpeg(ctx, "", nil, "-i", "file:"+path,
			"-map", fmt.Sprintf("0:%d", m.videoIndex), "-c", "copy", "-f", "null", "-")
		if err != nil {
			return nil, err
		}
		if m.duration <= 0 {
			return nil, errors.New("can't determine the duration")
		}
	}
	if m.videoKbps == 0 {
		m.videoKbps = float64(m.size) * 8 / 1000 / m.duration
	}
	return m, nil
}

func parseProbe(data []byte) (*media, error) {
	var p struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			Index       int            `json:"index"`
			Type        string         `json:"codec_type"`
			Codec       string         `json:"codec_name"`
			Width       int            `json:"width"`
			Height      int            `json:"height"`
			SAR         string         `json:"sample_aspect_ratio"`
			FrameRate   string         `json:"avg_frame_rate"`
			BitRate     string         `json:"bit_rate"`
			Transfer    string         `json:"color_transfer"`
			Disposition map[string]int `json:"disposition"`
			SideData    []struct {
				Rotation float64 `json:"rotation"`
			} `json:"side_data_list"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("bad ffprobe output: %w", err)
	}
	m := &media{videoIndex: -1}
	m.duration, _ = strconv.ParseFloat(p.Format.Duration, 64)
	for _, s := range p.Streams {
		rate, _ := strconv.ParseFloat(s.BitRate, 64)
		if s.Type == "audio" {
			if m.audioTracks == 0 {
				m.audioKbps, m.audioCodec = rate/1000, s.Codec
			}
			m.audioTracks++
		}
		if s.Type != "video" || m.videoIndex >= 0 || s.Disposition["attached_pic"] == 1 {
			continue
		}
		m.videoIndex, m.codec, m.videoKbps = s.Index, s.Codec, rate/1000
		m.width, m.height = s.Width, s.Height
		if sar := ratio(s.SAR); sar > 0 {
			m.width = int(math.Round(float64(s.Width) * sar))
		}
		for _, d := range s.SideData {
			if math.Mod(math.Abs(d.Rotation), 180) == 90 {
				m.width, m.height = m.height, m.width
			}
		}
		m.fps = ratio(s.FrameRate)
		m.hdr = s.Transfer == "smpte2084" || s.Transfer == "arib-std-b67"
	}
	if m.videoIndex < 0 || m.width < 1 || m.height < 1 {
		return nil, errors.New("no video in this file")
	}
	return m, nil
}

// ratio parses "30000/1001" or "4:3", returning 0 when undefined.
func ratio(s string) float64 {
	i := strings.IndexAny(s, "/:")
	if i < 0 {
		return 0
	}
	a, _ := strconv.ParseFloat(s[:i], 64)
	b, _ := strconv.ParseFloat(s[i+1:], 64)
	if b == 0 {
		return 0
	}
	return a / b
}
