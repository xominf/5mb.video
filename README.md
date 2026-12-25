# 10mb.video
Shrink videos so they fit under Discord's upload limit

```
10mb.video clip.mp4                      # free limit (20 MB)
10mb.video clip.mp4 -tier basic          # Nitro Basic (50 MB)
10mb.video clip.mp4 -size 8              # any size you like
10mb.video clip.mp4 -from 1:30 -to 2:00  # only keep that part
10mb.video *.mkv -out-dir small          # a whole batch
10mb.video                               # asks you what to do
```

It picks the resolution, frame rate and audio bitrate that suit the size, checks
the result, and tries again if it came out too big. Files that already fit are
left alone, or repackaged without re-encoding if Discord can't preview them (mkv).

## in a browser
No install: download `discord-video.html`, open it in a current Firefox, Chrome or
Edge and drop your videos in. Everything runs on your computer and nothing is
uploaded. It uses the browser's own video encoder, so the command line version
gives better quality and opens more formats (many H.265 files, for example). Keep
the format on H.264 there; AV1 and VP9 are very slow in Firefox.

The page includes [Mediabunny](https://github.com/Vanilagy/mediabunny) and its AAC
encoder, version 1.66.8, both under the MPL 2.0.

## install
Needs `ffmpeg` and `ffprobe` 5.1 or newer. `fdkaac` is optional and makes audio
sound better at low bitrates, if your distro builds it with HE-AAC.

To build this you need the Go compiler (1.21+):

```
go build
sudo install 10mb.video /usr/local/bin/
```

## settings
Options can go before or after the file names. `10mb.video -h` lists them all.

| | |
|---|---|
| `-tier` | `free` 20, `basic` 50, `nitro` 1024, `boost2` 50, `boost3` 100 |
| `-size` | exact target in MB, or `500k`, `1.5g` |
| `-quality` | `fast`, `balanced`, `best` |
| `-codec` | `h264` plays everywhere; `h265`, `av1`, `vp9` look better per MB |
| `-res`, `-fps` | `auto`, `source` or a number such as `720` and `30` |
| `-down`, `-preset`, `-threads` | finer control over the encode |
| `-audio`, `-voice`, `-music`, `-mute` | audio bitrate in kbps, or a ready-made choice |
| `-mix` | mix all audio tracks, for OBS recordings with a separate mic |
| `-from`, `-to`, `-len` | trim |
| `-o`, `-out-dir`, `-s`, `-y` | where the output goes, and overwriting |
| `-force`, `-keep-metadata`, `-dry-run`, `-quiet` | everything else |

## notes
- Limits were checked in December 2026. Discord changes them now and then; use
  `-size` if yours differs.
- Tags such as GPS location are removed from anything it encodes or repackages.
  A file that already fits and is only copied with `-o` keeps them; add `-force`.
- `fast` uses one pass, and so does `av1`; the rest use two for better quality.
