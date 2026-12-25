// Tests of the steps that the protocol shows only through a whole detection:
// colours, scaling, the model's input and the boxes. Prints one line per
// check and exits with 1 when one does not hold. Started by sidecar_test.go
// with the directory testdata as its argument, whose README.md says how the
// expected values were made.
#include <math.h>
#include <stdlib.h>

#include <fstream>
#include <iterator>
#include <limits>
#include <string>
#include <vector>

#include "../src/decode.h"
#include "../src/nanodet.h"
#include "check.h"

namespace {

std::vector<uint8_t> file(const std::string& path) {
    std::ifstream in(path, std::ios::binary);
    std::vector<uint8_t> bytes((std::istreambuf_iterator<char>(in)), std::istreambuf_iterator<char>());
    if (bytes.empty()) line(false, path.c_str(), "cannot be read");
    return bytes;
}

// A binary PPM as ffmpeg writes it.
Picture ppm(const std::string& path) {
    const std::vector<uint8_t> bytes = file(path);
    int width = 0, height = 0;
    if (sscanf(std::string(bytes.begin(), bytes.begin() + std::min<ptrdiff_t>(32, ptrdiff_t(bytes.size()))).c_str(), "P6 %d %d 255", &width, &height) != 2) {
        line(false, path.c_str(), "is no PPM");
        exit(1);
    }
    Picture p(width, height);
    std::copy(bytes.end() - ptrdiff_t(p.rgb.size()), bytes.end(), p.rgb.begin());
    return p;
}

void largest(const char* what, int difference, int allowed) {
    line(difference <= allowed, what, ("largest difference " + std::to_string(difference)).c_str());
}

// A keyframe of 8x8 patches of 16x16 pixels, one colour each; colours.ppm has
// one pixel per patch, as swscale converts it. Six pixels along the edges are
// left out: swscale interpolates chroma there, over up to four pixels, where
// the sidecar repeats it.
void colours(const std::string& dir, const std::string& name, Codec codec) {
    const std::vector<uint8_t> stream = file(dir + "/" + name);
    const Decoded decoded = decode(codec, {stream.data(), stream.size()}, kSubStream);
    if (const Refusal* no = std::get_if<Refusal>(&decoded)) return line(false, name.c_str(), no->message.c_str());
    const Picture& got = std::get<Picture>(decoded);
    const Picture want = ppm(dir + "/" + name + ".ppm");
    int worst = 0;
    for (int y = 0; y < got.height; y++) {
        for (int x = 0; x < got.width; x++) {
            if (x % 16 < 6 || x % 16 > 9 || y % 16 < 6 || y % 16 > 9) continue;
            for (int c = 0; c < 3; c++) {
                worst = std::max(worst, abs(got.rgb[size_t(y * got.width + x) * 3 + c] - want.rgb[size_t(y / 16 * 8 + x / 16) * 3 + c]));
            }
        }
    }
    line(got.width == 128 && got.height == 128, name.c_str(), "128x128");
    largest(name.c_str(), worst, 2);
}

void area(const std::string& dir) {
    const Picture want = ppm(dir + "/area-small.ppm");
    const Picture got = shrink(ppm(dir + "/area.ppm"), {want.width, want.height});
    int worst = 0;
    for (size_t i = 0; i < want.rgb.size(); i++) worst = std::max(worst, abs(got.rgb[i] - want.rgb[i]));
    largest("shrink", worst, 1);
}

void near(const char* what, float got, float want) {
    line(fabsf(got - want) < 1e-4f, what, (std::to_string(got) + ", want " + std::to_string(want)).c_str());
}

// Half size, 70 rows of padding above and below. The numbers are runner.py's:
// B, G and R less 103.53, 116.28 and 123.675, over 57.375, 57.12 and 58.395.
void input() {
    Picture p(640, 360);
    for (size_t i = 0; i < p.rgb.size(); i += 3) p.rgb[i] = 200, p.rgb[i + 1] = 100, p.rgb[i + 2] = 50;
    const ncnn::Mat in = nanodet::model_input(p, nanodet::letterbox(p.width, p.height));
    line(in.w == 320 && in.h == 320 && in.c == 3, "input", "320x320x3");
    const float filled[] = {-0.932985f, -0.285014f, 1.307047f}, empty[] = {-1.804444f, -2.035714f, -2.117905f};
    for (int c = 0; c < 3; c++) {
        near("input, first row of the picture", in.channel(c).row(70)[0], filled[c]);
        near("input, last row of the picture", in.channel(c).row(249)[319], filled[c]);
        near("input, above it", in.channel(c).row(69)[0], empty[c]);
        near("input, below it", in.channel(c).row(250)[319], empty[c]);
    }
    const nanodet::Letterbox tall = nanodet::letterbox(100, 201);
    line(tall.width == 159 && tall.height == 320 && tall.x == 80 && tall.y == 0, "letterbox", "of a tall picture");
}

// The model's output with nothing in it, and one box: at the point (x, y) of
// the 40x40 grid with stride 8, 3 strides to every side.
ncnn::Mat nothing() {
    ncnn::Mat out(80 + 4 * 8, 40 * 40 + 20 * 20 + 10 * 10 + 5 * 5);
    out.fill(0.f);
    return out;
}
float* put(ncnn::Mat& out, int x, int y, int label, float score) {
    float* row = out.row(y * 40 + x);
    row[label] = score;
    for (int side = 0; side < 4; side++) row[80 + side * 8 + 3] = 100;
    return row;
}

void boxes() {
    const nanodet::Letterbox l = nanodet::letterbox(640, 360);
    const auto read = [&](const ncnn::Mat& out) { return nanodet::read_output(out, l, 640, 360); };

    ncnn::Mat one = nothing();
    put(one, 10, 20, 0, 0.9f);  // the point (80, 160): 56 to 104 across, 136 to 184 down
    const std::vector<Detection> found = read(one);
    line(found.size() == 1 && found[0].label == 0 && found[0].score == 0.9f, "one box", "found");
    if (found.size() != 1) return;
    near("box, left", found[0].box.left, 56.f / 320);
    near("box, top", found[0].box.top, (136.f - 70) / 180);
    near("box, right", found[0].box.right, 104.f / 320);
    near("box, bottom", found[0].box.bottom, (184.f - 70) / 180);

    float* row = put(one, 10, 20, 0, 0.9f);
    row[80 + 2] = 100;  // the left side: two bins, equally likely
    near("box, between two bins", read(one)[0].box.left, 60.f / 320);

    ncnn::Mat close = nothing();
    put(close, 10, 20, 0, 0.8f);
    put(close, 11, 20, 0, 0.9f);  // IoU 40 / 56
    const std::vector<Detection> kept = read(close);
    line(kept.size() == 1 && kept[0].score == 0.9f, "two boxes with IoU 0.71", "the better one stays");
    put(close, 11, 20, 2, 0.7f);
    line(read(close).size() == 2, "a box of another class", "stays");

    ncnn::Mat apart = nothing();
    put(apart, 10, 20, 0, 0.8f);
    put(apart, 13, 20, 0, 0.9f);  // IoU 24 / 72
    line(read(apart).size() == 2, "two boxes with IoU 0.33", "both stay");

    ncnn::Mat low = nothing();
    put(low, 10, 20, 0, 0.19f);
    line(read(low).empty(), "a score under the floor", "left out");

    for (const float bad : {std::numeric_limits<float>::quiet_NaN(), std::numeric_limits<float>::infinity()}) {
        ncnn::Mat broken = nothing();
        put(broken, 10, 20, 0, 0.9f)[80 + 5] = bad;
        put(broken, 30, 20, 0, bad);
        line(read(broken).empty(), "a box or score that is not a number", "left out");
    }
}

}  // namespace

int main(int argc, char** argv) {
    if (argc != 2) return 2;
    const std::string dir = argv[1];
    for (const char* name : {"colours-601.h264", "colours-601-full.h264", "colours-709.h264", "colours-709-full.h264", "colours-unnamed-422.h264"}) {
        colours(dir, name, Codec::h264);
    }
    colours(dir, "colours-709.h265", Codec::h265);
    area(dir);
    input();
    boxes();
    return failures != 0;
}
