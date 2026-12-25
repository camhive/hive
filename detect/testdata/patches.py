"""Makes the pictures of the colour and scaling tests (colours-*, area*.ppm)
next to itself, and with ffmpeg's swscale the values to expect. Needs numpy
and ffmpeg with libx264 and libx265: python3 patches.py"""
import pathlib, subprocess, numpy as np

here, rng = pathlib.Path(__file__).parent, np.random.default_rng(198)


def ffmpeg(stdin, *args):
    return subprocess.run(["ffmpeg", "-nostdin", "-loglevel", "error", *args], input=stdin, stdout=subprocess.PIPE, check=True).stdout


def ppm(name, rgb):
    (here / name).write_bytes(b"P6\n%d %d\n255\n" % rgb.shape[1::-1] + rgb.astype(np.uint8).tobytes())


# 8x8 patches of 16x16 pixels in random colours, as one keyframe; the .ppm has
# one pixel per patch, taken from its middle.
def colours(name, pixels, full=False, matrix=None):
    planes = [(0, 255)] * 3 if full else [(16, 235), (16, 240), (16, 240)]
    raw = b"".join(rng.integers(lo, hi + 1, (8, 8), np.uint8).repeat(16, 0).repeat(16, 1).tobytes() for lo, hi in planes)
    h265 = name.endswith("h265")
    options = "keyint=1:repeat-headers=1" + (f":colormatrix={matrix}" if matrix else "")
    options += ":log-level=error" if h265 else ":fullrange=on" if full else ""
    stream = ffmpeg(raw, "-f", "rawvideo", "-pix_fmt", "yuv444p", "-s", "128x128", "-i", "pipe:", "-vf", f"format={pixels}",
                    "-c:v", "libx265" if h265 else "libx264", "-preset", "slow", "-crf", "4", "-frames:v", "1",
                    "-x265-params" if h265 else "-x264-params", options,
                    "-bsf:v", f"filter_units=remove_types={39 if h265 else 6}", "-f", "hevc" if h265 else "h264", "pipe:")
    (here / name).write_bytes(stream)
    rgb = ffmpeg(stream, "-i", "pipe:", "-vf", "scale=flags=accurate_rnd+full_chroma_int+bitexact", "-f", "rawvideo", "-pix_fmt", "rgb24", "pipe:")
    ppm(name + ".ppm", np.frombuffer(rgb, np.uint8).reshape(128, 128, 3)[8::16, 8::16])


colours("colours-601.h264", "yuv420p", matrix="smpte170m")
colours("colours-601-full.h264", "yuv420p", full=True, matrix="smpte170m")
colours("colours-709.h264", "yuv420p", matrix="bt709")
colours("colours-709-full.h264", "yuv444p", full=True, matrix="bt709")
colours("colours-unnamed-422.h264", "yuv422p")
colours("colours-709.h265", "yuv420p", matrix="bt709")

# Noise over a slope. R, G and B go through the scaler as the three planes of
# 4:4:4, so that nothing converts them.
y, x = np.mgrid[0:67, 0:101]
picture = (np.stack([x * 2, y * 3, 255 - x - y], 2) + rng.integers(-60, 61, (67, 101, 3))).clip(0, 255).astype(np.uint8)
ppm("area.ppm", picture)
small = ffmpeg(picture.transpose(2, 0, 1).tobytes(), "-f", "rawvideo", "-pix_fmt", "yuv444p", "-s", "101x67", "-i", "pipe:",
               "-vf", "scale=37:29:flags=area+accurate_rnd", "-f", "rawvideo", "-pix_fmt", "yuv444p", "pipe:")
ppm("area-small.ppm", np.frombuffer(small, np.uint8).reshape(3, 29, 37).transpose(1, 2, 0))
