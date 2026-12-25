# Test pictures

A synthetic scene, drawn by `draw.py` (needs numpy): a wall, a door, a
window and a standing figure that the model takes for a person. No
photograph and no real person, so there is no licence to keep and nobody's
picture in a hive. `person.h264`, `person.h265` and `person.jpg` are also
built into `camhive-detect` as its self-test, with the expected answer in
`src/selftest.cc`.

| File | What |
|---|---|
| `person.h264`, `person.h265` | the scene as one keyframe of 640x360, parameter sets in front |
| `person.jpg` | the scene as a baseline JPEG, 4:2:0 |
| `slices.h264`, `slices.h265` | the same in four slices, to leave one out |
| `main10.h265` | the same with 10 bits per sample, which is refused |
| `interlaced.h264` | the same, coded as interlaced, which is refused |
| `colours-*.h264`, `colours-*.h265` | random colours in patches, with BT.601 and BT.709, limited and full range, 4:2:0, 4:2:2 and 4:4:4; each with a `.ppm` of one pixel per patch as FFmpeg's swscale converts it |
| `area.ppm`, `area-small.ppm` | noise, and the same scaled by FFmpeg's area scaler |
| `3840x2160.h264`, `3840x2160.h265` | plain grey, the largest size there is |

Made with FFmpeg 9.1, libx264 and libx265, the encoders' own SEI text
removed:

```bash
python3 draw.py person.ppm
ffmpeg -i person.ppm -c:v libx264 -preset veryslow -pix_fmt yuv420p -frames:v 1 -crf 24 -x264-params keyint=1:repeat-headers=1 -bsf:v filter_units=remove_types=6 -f h264 person.h264
ffmpeg -i person.ppm -c:v libx265 -preset slow -pix_fmt yuv420p -frames:v 1 -crf 24 -x265-params keyint=1:repeat-headers=1 -bsf:v filter_units=remove_types=39 -f hevc person.h265
ffmpeg -i person.ppm -vf format=yuvj420p -q:v 4 -frames:v 1 person.jpg
```

The sliced ones add `slices=4` and use CRF 30, the interlaced one adds
`tff=1` and uses CRF 34, `main10` uses
`yuv420p10le` and CRF 34, the grey ones `-f lavfi -i
color=gray:s=3840x2160` and CRF 40.

`patches.py` makes the `colours-*` and `area*` files.
