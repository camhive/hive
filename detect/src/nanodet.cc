#include "nanodet.h"

#include <algorithm>
#include <array>
#include <cmath>
#include <stdexcept>

namespace {

constexpr int kInput = 320;  // the model's square input
constexpr int kClasses = 80, kBins = 8, kRow = kClasses + 4 * kBins;
constexpr float kOverlap = 0.5f;  // IoU from which the lower of two boxes goes
constexpr size_t kMaxDetections = 100;
constexpr float kMean[] = {103.53f, 116.28f, 123.675f}, kStd[] = {57.375f, 57.12f, 58.395f};  // B, G, R

// The bench shrinks every frame to this first, by area; only then comes the
// bilinear resize to the model's input. Without it, a picture several times
// the input's size would lose small figures to aliasing.
constexpr int kFrameWidth = 640, kFrameHeight = 360;

// One point of the model's output grid.
struct Point {
    float x, y, stride;
};

std::vector<Point> grid() {
    std::vector<Point> points;
    for (int stride : {8, 16, 32, 64}) {
        const int n = (kInput + stride - 1) / stride;
        for (int y = 0; y < n; y++) {
            for (int x = 0; x < n; x++) points.push_back({float(x * stride), float(y * stride), float(stride)});
        }
    }
    return points;
}

// The distance from a point to one side of its box, in strides: the mean of
// a distribution over the bins.
float distance(const float* bins) {
    const float top = *std::max_element(bins, bins + kBins);
    float sum = 0, mean = 0;
    for (int i = 0; i < kBins; i++) {
        const float p = std::exp(bins[i] - top);
        sum += p;
        mean += p * float(i);
    }
    return mean / sum;
}

Box box_at(const Point& p, const float* row, const nanodet::Letterbox& l, int width, int height) {
    const float* bins = row + kClasses;
    const auto fraction = [&](float at, int offset, int side) { return float(std::clamp((at - offset) / l.scale / side, 0.0, 1.0)); };
    return {fraction(p.x - distance(bins) * p.stride, l.x, width), fraction(p.y - distance(bins + kBins) * p.stride, l.y, height),
            fraction(p.x + distance(bins + 2 * kBins) * p.stride, l.x, width), fraction(p.y + distance(bins + 3 * kBins) * p.stride, l.y, height)};
}

// False for a box out of an output with NaN or infinities in it: the answer's
// JSON has no way to write one.
bool finite(const Box& b) { return std::isfinite(b.left) && std::isfinite(b.top) && std::isfinite(b.right) && std::isfinite(b.bottom); }

float overlap(const Box& a, const Box& b) {
    const float width = std::min(a.right, b.right) - std::max(a.left, b.left), height = std::min(a.bottom, b.bottom) - std::max(a.top, b.top);
    if (width <= 0 || height <= 0) return 0;
    const auto area = [](const Box& r) { return (r.right - r.left) * (r.bottom - r.top); };
    const float both = width * height;
    return both / (area(a) + area(b) - both + 1e-9f);
}

// Greedy non-maximum suppression within each class.
std::vector<Detection> suppress(std::vector<Detection> all) {
    std::stable_sort(all.begin(), all.end(), [](const Detection& a, const Detection& b) { return a.score > b.score; });
    std::vector<Detection> kept;
    for (const Detection& d : all) {
        const bool covered = std::any_of(kept.begin(), kept.end(),
                                         [&](const Detection& k) { return k.label == d.label && overlap(k.box, d.box) >= kOverlap; });
        if (!covered) kept.push_back(d);
        if (kept.size() == kMaxDetections) break;
    }
    return kept;
}

}  // namespace

namespace nanodet {

Letterbox letterbox(int width, int height) {
    const double scale = std::min(double(kInput) / width, double(kInput) / height);
    // nearbyint: half to even, as Python's round() on the bench.
    const int w = std::max(1, int(std::nearbyint(width * scale))), h = std::max(1, int(std::nearbyint(height * scale)));
    return {scale, w, h, (kInput - w) / 2, (kInput - h) / 2};
}

ncnn::Mat model_input(const Picture& p, const Letterbox& l) {
    const ncnn::Mat small = ncnn::Mat::from_pixels_resize(p.rgb.data(), ncnn::Mat::PIXEL_RGB2BGR, p.width, p.height, l.width, l.height);
    ncnn::Mat in(kInput, kInput, 3);
    if (small.empty() || in.empty()) throw std::bad_alloc();
    for (int c = 0; c < 3; c++) {
        ncnn::Mat channel = in.channel(c);
        channel.fill((0.f - kMean[c]) / kStd[c]);
        for (int y = 0; y < l.height; y++) {
            const float* from = small.channel(c).row(y);
            float* to = channel.row(l.y + y) + l.x;
            for (int x = 0; x < l.width; x++) to[x] = (from[x] - kMean[c]) / kStd[c];
        }
    }
    return in;
}

std::vector<Detection> read_output(const ncnn::Mat& out, const Letterbox& l, int width, int height) {
    static const std::vector<Point> points = grid();
    if (out.w != kRow || out.h != int(points.size()) || out.dims != 2 || out.elempack != 1) throw std::runtime_error("the model's output has another shape");
    std::vector<Detection> all;
    for (int i = 0; i < out.h; i++) {
        const float* row = out.row(i);
        for (int c = 0; c < kClasses; c++) {
            if (!(row[c] >= kMinScore) || !std::isfinite(row[c])) continue;
            const Box box = box_at(points[size_t(i)], row, l, width, height);
            if (finite(box)) all.push_back({c, row[c], box});
        }
    }
    return suppress(std::move(all));
}

}  // namespace nanodet

const std::vector<const char*>& class_names() {
    static const std::vector<const char*> names = {
        "person",        "bicycle",      "car",           "motorcycle",    "airplane",     "bus",           "train",
        "truck",         "boat",         "traffic light", "fire hydrant",  "stop sign",    "parking meter", "bench",
        "bird",          "cat",          "dog",           "horse",         "sheep",        "cow",           "elephant",
        "bear",          "zebra",        "giraffe",       "backpack",      "umbrella",     "handbag",       "tie",
        "suitcase",      "frisbee",      "skis",          "snowboard",     "sports ball",  "kite",          "baseball bat",
        "baseball glove", "skateboard",  "surfboard",     "tennis racket", "bottle",       "wine glass",    "cup",
        "fork",          "knife",        "spoon",         "bowl",          "banana",       "apple",         "sandwich",
        "orange",        "broccoli",     "carrot",        "hot dog",       "pizza",        "donut",         "cake",
        "chair",         "couch",        "potted plant",  "bed",           "dining table", "toilet",        "tv",
        "laptop",        "mouse",        "remote",        "keyboard",      "cell phone",   "microwave",     "oven",
        "toaster",       "sink",         "refrigerator",  "book",          "clock",        "vase",          "scissors",
        "teddy bear",    "hair drier",   "toothbrush"};
    return names;
}

NanoDet::NanoDet(const std::string& prefix) {
    net_.opt.num_threads = 1;
    if (net_.load_param((prefix + ".param").c_str()) || net_.load_model((prefix + ".bin").c_str())) {
        throw std::runtime_error("cannot load the model " + prefix);
    }
}

std::vector<Detection> NanoDet::detect(const Picture& full) const {
    const Size size = fit(full.width, full.height, kFrameWidth, kFrameHeight);
    const bool large = size.width < full.width || size.height < full.height;
    const Picture reduced = large ? shrink(full, size) : Picture();
    const Picture& picture = large ? reduced : full;

    const nanodet::Letterbox l = nanodet::letterbox(picture.width, picture.height);
    ncnn::Extractor run = net_.create_extractor();
    ncnn::Mat out;
    if (run.input("in0", nanodet::model_input(picture, l)) || run.extract("out0", out)) throw std::runtime_error("the model did not run");
    return nanodet::read_output(out, l, picture.width, picture.height);
}
