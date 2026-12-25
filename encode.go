package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const maxAttempts = 5

func process(ctx context.Context, o *options, file string) error {
	path, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	m, err := probe(ctx, path)
	if err != nil {
		return err
	}
	say := func(format string, a ...any) {
		if !o.quiet {
			fmt.Fprintf(os.Stderr, format+"\n", a...)
		}
	}
	say("%s: %s, %dx%d, %s", filepath.Base(path), mb(m.size), m.width, m.height, clock(m.duration))

	if m.size <= o.limit && playable(m) && !o.altered() {
		if o.output == "" {
			say("  already fits under %s, nothing to do (-force to re-encode)", mb(o.limit))
			return nil
		}
		if o.dryRun {
			say("  already fits, would copy it unchanged")
			return nil
		}
	}

	c := codecs[o.codec]
	out, err := outputPath(o, path, c.ext)
	if err != nil {
		return err
	}
	if m.size <= o.limit && playable(m) && !o.altered() &&
		strings.EqualFold(filepath.Ext(out), filepath.Ext(path)) {
		say("  already fits, copying it unchanged")
		return writeOutput(out, func(tmp string) error { return copyFile(path, tmp) })
	}

	if ext := filepath.Ext(out); m.size <= o.limit && remuxable(m) && !o.altered() && ext != ".webm" {
		if o.dryRun {
			say("  already fits, would repackage it without re-encoding\n  would write %s", out)
			return nil
		}
		if err := writeOutput(out, func(part string) error { return remux(ctx, o, m, part) }); err == nil {
			say("  already fits, repackaged without re-encoding")
			fmt.Println(out)
			return nil
		} else if ctx.Err() != nil {
			return err
		}
		// anything mp4 can't hold falls through to a normal encode
	}

	duration, err := clipLength(o, m.duration)
	if err != nil {
		return err
	}
	_, fdkErr := exec.LookPath("fdkaac")
	fdk := fdkErr == nil && c.ext == ".mp4"
	totalKbps := float64(o.limit) * safety * 8 / 1000 / duration
	audioKbps, mono := pickAudio(o, m, totalKbps, fdk)

	// fail on an impossible plan before doing any work
	p, err := makePlan(o, m, duration, float64(audioKbps)*125*duration)
	if err != nil {
		return err
	}
	describe := func() {
		fps := p.fps
		if fps == 0 {
			fps = m.fps
		}
		audio := "no audio"
		if audioKbps > 0 {
			audio = fmt.Sprintf("audio %d kbps", audioKbps)
		}
		say("  target %s: %s %dx%d @ %.4g fps, video %.0f kbps, %s",
			mb(o.limit), o.codec, p.width, p.height, fps, p.videoKbps, audio)
	}
	if o.dryRun {
		describe()
		say("  would write %s", out)
		return nil
	}

	tmp, err := os.MkdirTemp("", "discordvideo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	e := &encoder{o: o, m: m, dir: tmp, codec: c}
	if audioKbps > 0 {
		// encoded once and reused, so its exact size is known up front
		size, err := e.encodeAudio(ctx, duration, audioKbps, mono, fdk)
		if err != nil && fdk && ctx.Err() == nil {
			// some distros ship fdk-aac without HE-AAC
			audioKbps, mono = pickAudio(o, m, totalKbps, false)
			size, err = e.encodeAudio(ctx, duration, audioKbps, mono, false)
		}
		if err != nil {
			return fmt.Errorf("audio: %w", err)
		}
		if p, err = makePlan(o, m, duration, float64(size)); err != nil {
			return err
		}
	}
	describe()

	var size int64
	err = writeOutput(out, func(part string) error {
		size, err = e.fit(ctx, p, part, say)
		return err
	})
	if err != nil {
		return err
	}
	say("  done: %s (%.0f%% of the original)", mb(size), float64(size)*100/float64(m.size))
	fmt.Println(out)
	return nil
}

// playable reports whether Discord can preview the file as it is.
func playable(m *media) bool {
	switch strings.ToLower(filepath.Ext(m.path)) {
	case ".mp4", ".mov", ".webm":
	default:
		return false
	}
	switch m.codec {
	case "h264", "hevc", "av1", "vp8", "vp9":
		return true
	}
	return false
}

// remuxable reports whether the video stream can go into an mp4 as it is.
func remuxable(m *media) bool {
	return m.codec == "h264" || m.codec == "hevc" || m.codec == "av1"
}

func remux(ctx context.Context, o *options, m *media, out string) error {
	args := []string{"-y", "-i", "file:" + m.path, "-map", fmt.Sprintf("0:%d", m.videoIndex),
		"-map", "0:a:0?", "-c:v", "copy", "-c:a", "copy", "-movflags", "+faststart"}
	if m.audioCodec != "aac" {
		args = append(args, "-c:a", "aac", "-b:a", "160k")
	}
	if m.codec == "hevc" {
		args = append(args, "-tag:v", "hvc1")
	}
	if !o.keepMeta {
		args = append(args, "-map_metadata", "-1", "-map_chapters", "-1")
	}
	if _, err := ffmpeg(ctx, "", nil, append(args, "file:"+out)...); err != nil {
		return err
	}
	info, err := os.Stat(out)
	if err == nil && info.Size() > o.limit {
		err = errors.New("too big after repackaging")
	}
	return err
}

func outputPath(o *options, input, ext string) (string, error) {
	if o.output != "" {
		out, err := filepath.Abs(o.output)
		if err != nil {
			return "", err
		}
		if got := strings.ToLower(filepath.Ext(out)); got != ext && !(ext == ".mp4" && got == ".mov") {
			return "", fmt.Errorf("-o must end in %s for %s", ext, o.codec)
		}
		if info, err := os.Stat(out); err == nil {
			if in, err := os.Stat(input); err == nil && os.SameFile(info, in) {
				return "", errors.New("output would overwrite the input")
			}
			if !o.overwrite {
				return "", fmt.Errorf("%s already exists (-y to overwrite)", o.output)
			}
		}
		return out, nil
	}
	dir := o.outDir
	if o.beside {
		dir = filepath.Dir(input)
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if !o.dryRun {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
	}
	base := filepath.Base(input)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	stem := filepath.Join(dir, fmt.Sprintf("%.4gmb.%s", float64(o.limit)/mib, base))
	out := stem + ext
	for n := 2; ; n++ {
		info, err := os.Stat(out)
		if err != nil {
			return out, nil
		}
		in, err := os.Stat(input)
		if o.overwrite && (err != nil || !os.SameFile(info, in)) {
			return out, nil
		}
		out = fmt.Sprintf("%s-%d%s", stem, n, ext)
	}
}

// writeOutput has fn write to a temporary neighbour, so that a failed or
// cancelled run never leaves a broken file under the final name.
func writeOutput(out string, fn func(tmp string) error) error {
	ext := filepath.Ext(out)
	f, err := os.CreateTemp(filepath.Dir(out), ".partial-*"+ext)
	if err != nil {
		return err
	}
	part := f.Name()
	f.Close()
	defer os.Remove(part)
	if err := fn(part); err != nil {
		return err
	}
	if err := os.Chmod(part, 0o644); err != nil {
		return err
	}
	return os.Rename(part, out)
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

type encoder struct {
	o     *options
	m     *media
	codec codec
	dir   string // scratch directory, also ffmpeg's working directory
	audio string // encoded audio file, "" = none
	bytes int64  // its size
}

func (e *encoder) input(duration float64) []string {
	var a []string
	if e.o.from > 0 {
		a = append(a, "-ss", fmt.Sprintf("%.3f", e.o.from))
	}
	if duration < e.m.duration {
		a = append(a, "-t", fmt.Sprintf("%.3f", duration))
	}
	return append(a, "-i", "file:"+e.m.path)
}

func (e *encoder) encodeAudio(ctx context.Context, duration float64, kbps int, mono, fdk bool) (int64, error) {
	args := e.input(duration)
	if e.o.mix && e.m.audioTracks > 1 {
		var graph strings.Builder
		for i := 0; i < e.m.audioTracks; i++ {
			fmt.Fprintf(&graph, "[0:a:%d]", i)
		}
		fmt.Fprintf(&graph, "amix=inputs=%d:normalize=0,alimiter=level=disabled[a]", e.m.audioTracks)
		args = append(args, "-filter_complex", graph.String(), "-map", "[a]")
	} else {
		args = append(args, "-map", "0:a:0")
	}
	channels := "2"
	if mono {
		channels = "1"
	}
	args = append(args, "-map_metadata", "-1", "-ac", channels)
	bits := strconv.Itoa(kbps * 1000)
	b := e.bar("audio", duration)

	var err error
	switch {
	case e.codec.ext == ".webm":
		e.audio = "audio.webm"
		_, err = ffmpeg(ctx, e.dir, b, append(args, "-y", "-c:a", "libopus", "-b:a", bits, e.audio)...)
	case fdk && kbps <= 64:
		// HE-AAC sounds far better than plain AAC at these bitrates
		e.audio = "audio.m4a"
		profile := "5"
		if !mono && kbps <= 40 {
			profile = "29"
		}
		err = e.pipeFdkaac(ctx, append(args, "-ar", "44100", "-f", "wav", "-"), profile, bits)
	default:
		e.audio = "audio.m4a"
		rate := "48000"
		if kbps < 32 {
			rate = "24000"
		}
		_, err = ffmpeg(ctx, e.dir, b, append(args, "-y", "-ar", rate, "-c:a", "aac", "-b:a", bits, e.audio)...)
	}
	if err != nil {
		return 0, err
	}
	info, err := os.Stat(filepath.Join(e.dir, e.audio))
	if err != nil {
		return 0, err
	}
	e.bytes = info.Size()
	return e.bytes, nil
}

func (e *encoder) pipeFdkaac(ctx context.Context, args []string, profile, bits string) error {
	dec := exec.CommandContext(ctx, "ffmpeg", append([]string{"-v", "error", "-nostdin"}, args...)...)
	enc := exec.CommandContext(ctx, "fdkaac", "-S", "-I", "-p", profile, "-b", bits, "-o", e.audio, "-")
	dec.Dir, enc.Dir = e.dir, e.dir
	var decErr, encErr bytes.Buffer
	dec.Stderr, enc.Stderr = &decErr, &encErr
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	dec.Stdout, enc.Stdin = pw, pr
	if err := enc.Start(); err != nil {
		pr.Close()
		pw.Close()
		return err
	}
	pr.Close()
	derr := dec.Run()
	pw.Close()
	eerr := enc.Wait()
	if eerr != nil {
		return fmt.Errorf("fdkaac failed: %s", lastLines(encErr.String(), 3))
	}
	if derr != nil {
		return fmt.Errorf("ffmpeg failed: %s", lastLines(decErr.String(), 3))
	}
	return nil
}

// fit encodes until the result is under the limit. The first pass is only
// repeated when the resolution has to change.
func (e *encoder) fit(ctx context.Context, p *plan, out string, say func(string, ...any)) (int64, error) {
	twoPass := e.o.quality != "fast" && e.codec.encoder != "libsvtav1"
	analysed, enlarged := false, false
	autoSize := e.o.res == 0 && e.o.down == 1
	for attempt := 1; ; attempt++ {
		if twoPass && !analysed {
			if err := e.video(ctx, p, 1, ""); err != nil {
				return 0, err
			}
			analysed = true
		}
		pass := 0
		if twoPass {
			pass = 2
		}
		if err := e.video(ctx, p, pass, out); err != nil {
			return 0, err
		}
		info, err := os.Stat(out)
		if err != nil {
			return 0, err
		}
		size := info.Size()
		if size <= e.o.limit {
			// Static footage needs far fewer bits than planned for. If it was
			// shrunk and left room to spare, give it some resolution back once.
			spare := (float64(e.bytes) + p.videoKbps*125*p.duration) / float64(size)
			short, source := min(p.width, p.height), min(e.m.width, e.m.height)/2*2
			if spare > 1.5 && short < source && attempt == 1 && twoPass && autoSize {
				bigger := int(float64(short) * min(3, math.Sqrt(spare)*1.5))
				p.width, p.height = scaleTo(e.m.width, e.m.height, min(source, bigger))
				analysed, enlarged = false, true
				say("  came out at only %s, trying again at %dx%d", mb(size), p.width, p.height)
				continue
			}
			return size, nil
		}
		if attempt == maxAttempts {
			return 0, fmt.Errorf("still %s after %d tries; trim it, lower -res or raise -size", mb(size), attempt)
		}
		fixed := float64(e.bytes)
		ratio := (float64(e.o.limit)*safety - fixed) / (float64(size) - fixed)
		p.videoKbps *= ratio * 0.98
		// if lowering the bitrate didn't help, the encoder is at its floor
		if (attempt >= 2 && !enlarged || attempt >= 3) && autoSize && min(p.width, p.height) > 144 {
			p.width, p.height = scaleTo(p.width, p.height, max(144, min(p.width, p.height)*7/10))
			analysed = false
		}
		say("  came out at %s, retrying at %.0f kbps %dx%d", mb(size), p.videoKbps, p.width, p.height)
	}
}

// video runs one encode. pass is 0 for single pass, else 1 or 2.
func (e *encoder) video(ctx context.Context, p *plan, pass int, out string) error {
	args := append([]string{"-y"}, e.input(p.duration)...)
	if pass != 1 && e.audio != "" {
		args = append(args, "-i", e.audio)
	}
	args = append(args, "-map", fmt.Sprintf("0:%d", e.m.videoIndex))
	if pass != 1 && e.audio != "" {
		args = append(args, "-map", "1:a:0", "-c:a", "copy")
	}
	args = append(args, "-vf", e.filters(p), "-pix_fmt", "yuv420p",
		"-fps_mode", "vfr") // otherwise the passes get different timing and x264 rejects the stats
	args = append(args, e.codecArgs(p, pass)...)

	if !e.o.keepMeta {
		args = append(args, "-map_metadata", "-1", "-map_chapters", "-1")
	}
	label := "encoding"
	if pass == 1 {
		label = "pass 1/2"
		args = append(args, "-f", "null", "-")
	} else {
		if pass == 2 {
			label = "pass 2/2"
		}
		if e.codec.ext == ".mp4" {
			args = append(args, "-movflags", "+faststart")
		}
		args = append(args, "file:"+out)
	}
	_, err := ffmpeg(ctx, e.dir, e.bar(label, p.duration), args...)
	return err
}

func (e *encoder) filters(p *plan) string {
	var f []string
	if p.fps > 0 {
		f = append(f, fmt.Sprintf("fps=%.5f", p.fps))
	}
	f = append(f, fmt.Sprintf("scale=%d:%d:flags=lanczos", p.width, p.height), "setsar=1")
	if e.m.hdr {
		f = append(f, "zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,"+
			"tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv")
	}
	return strings.Join(f, ",")
}

func (e *encoder) codecArgs(p *plan, pass int) []string {
	preset := e.o.preset
	if preset == "" {
		preset = e.codec.presets[e.o.quality]
	}
	args := []string{"-c:v", e.codec.encoder, "-b:v", fmt.Sprintf("%.0f", p.videoKbps*1000)}
	if e.o.threads > 0 && e.o.codec != "av1" && e.o.codec != "h265" {
		args = append(args, "-threads", strconv.Itoa(e.o.threads))
	}
	switch e.o.codec {
	case "h265":
		params := "log-level=error"
		if e.o.threads > 0 {
			params += fmt.Sprintf(":pools=%d", e.o.threads)
		}
		if pass > 0 {
			params += fmt.Sprintf(":pass=%d:stats=x265.log", pass)
		}
		return append(args, "-preset", preset, "-tag:v", "hvc1", "-x265-params", params)
	case "av1":
		args = append(args, "-preset", preset)
		if e.o.threads > 0 {
			args = append(args, "-svtav1-params", fmt.Sprintf("lp=%d", e.o.threads))
		}
		return args
	case "vp9":
		if pass == 1 {
			preset = "5"
		}
		args = append(args, "-deadline", "good", "-cpu-used", preset, "-row-mt", "1", "-tile-columns", "2")
	default:
		args = append(args, "-preset", preset)
	}
	if pass > 0 {
		args = append(args, "-pass", strconv.Itoa(pass), "-passlogfile", "pass")
	}
	return args
}

type progress func(seconds float64, done bool)

func (e *encoder) bar(label string, duration float64) progress {
	if e.o.quiet || !isTerminal(os.Stderr) {
		return nil
	}
	return func(seconds float64, done bool) {
		f := max(0, min(1, seconds/duration))
		if done {
			f = 1
		}
		n := int(f * 30)
		fmt.Fprintf(os.Stderr, "\r  %-8s [%s%s] %3.0f%%", label,
			strings.Repeat("#", n), strings.Repeat("-", 30-n), f*100)
		if done {
			fmt.Fprintln(os.Stderr)
		}
	}
}

// ffmpeg runs one command and returns the last timestamp it reached.
func ffmpeg(ctx context.Context, dir string, report progress, args ...string) (float64, error) {
	args = append([]string{"-v", "error", "-nostdin", "-nostats", "-progress", "pipe:1"}, args...)
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	var seconds float64
	lines := bufio.NewScanner(stdout)
	for lines.Scan() {
		key, value, _ := strings.Cut(lines.Text(), "=")
		if key != "out_time_us" {
			continue
		}
		if us, err := strconv.ParseFloat(value, 64); err == nil {
			seconds = us / 1e6
			if report != nil {
				report(seconds, false)
			}
		}
	}
	if err := cmd.Wait(); err != nil {
		if report != nil {
			fmt.Fprintln(os.Stderr)
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, fmt.Errorf("ffmpeg failed: %s", lastLines(stderr.String(), 5))
	}
	if report != nil {
		report(seconds, true)
	}
	return seconds, nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n  ")
}

func mb(n int64) string {
	return fmt.Sprintf("%.2f MB", float64(n)/mib)
}

func clock(seconds float64) string {
	s := int(seconds + 0.5)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}
