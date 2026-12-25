// Fit videos under Discord's upload limit.
//
// Needs ffmpeg and ffprobe. fdkaac is optional (better audio at low bitrates).
//
// To build this you need the Go compiler:
// go build
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const usage = `Usage: %[1]s [OPTIONS] FILE...

Shrink videos so they fit under Discord's upload limit.
Run it with no arguments for a guided mode.

Examples:
  %[1]s clip.mp4                       fit into the free limit (20 MB)
  %[1]s clip.mp4 -tier basic           fit into Nitro Basic's 50 MB
  %[1]s clip.mp4 -size 8               fit into 8 MB
  %[1]s clip.mp4 -from 1:30 -to 2:00   only keep that part
  %[1]s *.mkv -quality fast -out-dir small

Size:
  -tier NAME       free (20), basic (50), nitro (1024), boost2 (50),
                   boost3 (100)                             (default free)
  -size MB         exact target instead of a tier; also takes 500k, 1.5g

Video:
  -quality NAME    fast, balanced or best              (default balanced)
  -codec NAME      h264, h265, av1 or vp9                  (default h264)
                   h264 plays everywhere; the others look better per MB
  -res N           auto, source, or a short side like 720  (default auto)
  -down N          divide resolution by N; 100 or more = width in pixels
  -fps N           auto, source, or a maximum like 30      (default auto)
  -preset NAME     raw encoder preset, overrides -quality's choice
  -threads N       limit encoder threads                    (default all)

Audio:
  -audio KBPS      audio bitrate                           (default auto)
  -voice           16 kbps mono, for speech
  -music           64 kbps stereo (128 without fdkaac)
  -mute            no audio
  -mix             mix all audio tracks (OBS game + mic recordings)

Trim (seconds, m:ss or h:mm:ss):
  -from TIME       start here
  -to TIME         stop here
  -len TIME        keep this much

Output:
  -o FILE          output file (single input only)
  -out-dir DIR     where to put outputs     (default current directory)
  -s               put outputs next to their source
  -y               overwrite existing files
  -force           re-encode even if the file already fits
  -keep-metadata   keep tags such as GPS location (stripped by default)
  -dry-run         show the plan, encode nothing
  -quiet           only print errors and output paths
`

const mib = 1024 * 1024

var tiers = map[string]int64{
	"free":   20 * mib,
	"basic":  50 * mib,
	"boost2": 50 * mib,
	"boost3": 100 * mib,
	"nitro":  1024 * mib,
}

type options struct {
	limit                    int64
	quality, codec, preset   string
	res, fps                 int // 0 = auto, -1 = source
	down                     float64
	threads, audio           int
	voice, music, mute, mix  bool
	from, to, length         float64
	output, outDir           string
	beside, overwrite, force bool
	keepMeta, dryRun, quiet  bool
}

// altered reports whether the user asked for anything beyond a smaller file,
// in which case an already small input still has to be encoded.
func (o *options) altered() bool {
	return o.force || o.mute || o.mix || o.voice || o.music || o.audio > 0 ||
		o.from > 0 || o.to > 0 || o.length > 0 || o.down != 1 ||
		o.res > 0 || o.fps > 0 || o.codec != "h264"
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:]))
}

func run(ctx context.Context, args []string) int {
	if len(args) == 0 && isTerminal(os.Stdin) {
		var err error
		if args, err = wizard(os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
	}
	o, files, err := parseArgs(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Printf(usage, filepath.Base(os.Args[0]))
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		fmt.Fprintln(os.Stderr, "run with -h for help")
		return 2
	}
	for _, exe := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(exe); err != nil {
			fmt.Fprintf(os.Stderr, "error: %s not found, install ffmpeg first\n", exe)
			return 1
		}
	}

	failed := 0
	for _, file := range files {
		err := process(ctx, o, file)
		if ctx.Err() != nil {
			fmt.Fprintln(os.Stderr, "\ncancelled")
			return 130
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %s: %v\n", file, err)
			failed++
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// parseArgs accepts flags before, between and after the file names.
func parseArgs(args []string) (*options, []string, error) {
	o := &options{}
	fs := flag.NewFlagSet("", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	tier := fs.String("tier", "free", "")
	size := fs.String("size", "", "")
	res := fs.String("res", "auto", "")
	fps := fs.String("fps", "auto", "")
	from := fs.String("from", "", "")
	to := fs.String("to", "", "")
	length := fs.String("len", "", "")
	fs.StringVar(&o.quality, "quality", "balanced", "")
	fs.StringVar(&o.codec, "codec", "h264", "")
	fs.StringVar(&o.preset, "preset", "", "")
	fs.Float64Var(&o.down, "down", 1, "")
	fs.IntVar(&o.threads, "threads", 0, "")
	fs.IntVar(&o.audio, "audio", 0, "")
	fs.BoolVar(&o.voice, "voice", false, "")
	fs.BoolVar(&o.music, "music", false, "")
	fs.BoolVar(&o.mute, "mute", false, "")
	fs.BoolVar(&o.mix, "mix", false, "")
	fs.StringVar(&o.output, "o", "", "")
	fs.StringVar(&o.outDir, "out-dir", "", "")
	fs.BoolVar(&o.beside, "s", false, "")
	fs.BoolVar(&o.overwrite, "y", false, "")
	fs.BoolVar(&o.force, "force", false, "")
	fs.BoolVar(&o.keepMeta, "keep-metadata", false, "")
	fs.BoolVar(&o.dryRun, "dry-run", false, "")
	fs.BoolVar(&o.quiet, "quiet", false, "")

	var files []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, nil, err
		}
		rest := fs.Args()
		if n := len(args) - len(rest); n > 0 && args[n-1] == "--" {
			files = append(files, rest...)
			break
		}
		if len(rest) == 0 {
			break
		}
		files = append(files, rest[0])
		args = rest[1:]
	}

	var ok bool
	if o.limit, ok = tiers[*tier]; !ok {
		return nil, nil, fmt.Errorf("unknown tier %q (free, basic, nitro, boost2, boost3)", *tier)
	}
	var err error
	if *size != "" {
		if o.limit, err = parseSize(*size); err != nil {
			return nil, nil, err
		}
	}
	if o.res, err = parseLimit("res", *res); err != nil {
		return nil, nil, err
	}
	if o.fps, err = parseLimit("fps", *fps); err != nil {
		return nil, nil, err
	}
	for _, t := range []struct {
		text string
		dst  *float64
	}{{*from, &o.from}, {*to, &o.to}, {*length, &o.length}} {
		if t.text == "" {
			continue
		}
		if *t.dst, err = parseTime(t.text); err != nil {
			return nil, nil, err
		}
	}

	if o.codec == "hevc" {
		o.codec = "h265"
	}
	switch {
	case len(files) == 0:
		return nil, nil, errors.New("no file given")
	case codecs[o.codec].encoder == "":
		return nil, nil, fmt.Errorf("unknown codec %q (h264, h265, av1, vp9)", o.codec)
	case o.quality != "fast" && o.quality != "balanced" && o.quality != "best":
		return nil, nil, fmt.Errorf("unknown quality %q (fast, balanced, best)", o.quality)
	case !(o.down >= 1):
		return nil, nil, errors.New("-down cannot be less than 1")
	case o.down != 1 && o.res != 0:
		return nil, nil, errors.New("use either -down or -res, not both")
	case o.audio < 0 || o.threads < 0:
		return nil, nil, errors.New("-audio and -threads cannot be negative")
	case *to != "" && *length != "":
		return nil, nil, errors.New("use either -to or -len, not both")
	case *to != "" && o.to <= o.from:
		return nil, nil, errors.New("-to must be after -from")
	case *length != "" && o.length <= 0:
		return nil, nil, errors.New("-len must be more than zero")
	case o.output != "" && len(files) > 1:
		return nil, nil, errors.New("-o only works with one input, use -out-dir")
	}
	return o, files, nil
}

// parseLimit reads "auto" (0), "source" (-1) or a positive number.
func parseLimit(name, s string) (int, error) {
	switch s {
	case "auto":
		return 0, nil
	case "source":
		return -1, nil
	}
	n, err := strconv.Atoi(strings.TrimSuffix(s, "p"))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("bad -%s %q: want auto, source or a number", name, s)
	}
	return n, nil
}

// parseSize reads a size in MB, or with a k/m/g suffix.
func parseSize(s string) (int64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	t = strings.TrimSuffix(strings.TrimSuffix(t, "b"), "i")
	unit := float64(mib)
	if t != "" {
		switch t[len(t)-1] {
		case 'k':
			unit, t = 1024, t[:len(t)-1]
		case 'm':
			t = t[:len(t)-1]
		case 'g':
			unit, t = 1024*mib, t[:len(t)-1]
		}
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
	if err != nil || !(n > 0 && n < 1e6) {
		return 0, fmt.Errorf("bad size %q: try 8, 500k or 1.5g", s)
	}
	return int64(n * unit), nil
}

// parseTime reads seconds, m:ss or h:mm:ss.
func parseTime(s string) (float64, error) {
	parts := strings.Split(s, ":")
	total := 0.0
	for _, p := range parts {
		n, err := strconv.ParseFloat(p, 64)
		if err != nil || !(n >= 0 && n < 1e7) || len(parts) > 3 {
			return 0, fmt.Errorf("bad time %q: try 90, 1:30 or 1:02:03", s)
		}
		total = total*60 + n
	}
	return total, nil
}

// wizard asks for the common settings and returns equivalent arguments.
func wizard(in io.Reader) ([]string, error) {
	r := bufio.NewReader(in)
	ask := func(question string) (string, error) {
		fmt.Fprint(os.Stderr, question)
		line, err := r.ReadString('\n')
		line = strings.TrimSpace(line)
		if err != nil && line == "" {
			return "", errors.New("no input")
		}
		return line, nil
	}
	file, err := ask("Video file (you can drag it in here): ")
	if err != nil {
		return nil, err
	}
	if file = cleanPath(file); file == "" {
		return nil, errors.New("no file given")
	}
	var args []string
	for _, q := range []struct{ flag, question string }{
		{"-tier", "Limit: free, basic, nitro, boost2, boost3, or a size in MB [free]: "},
		{"-quality", "Quality: fast, balanced, best [balanced]: "},
		{"-from", "Start at, e.g. 1:30 [beginning]: "},
		{"-to", "Stop at, e.g. 2:00 [end]: "},
	} {
		answer, err := ask(q.question)
		if err != nil {
			return nil, err
		}
		if answer == "" {
			continue
		}
		if _, known := tiers[answer]; q.flag == "-tier" && !known {
			q.flag = "-size"
		}
		args = append(args, q.flag, answer)
	}
	return append(args, "--", file), nil
}

// cleanPath undoes the quoting terminals add to dragged in files.
func cleanPath(s string) string {
	if _, err := os.Stat(s); err == nil {
		return s
	}
	if len(s) >= 2 && (s[0] == '\'' || s[0] == '"') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
