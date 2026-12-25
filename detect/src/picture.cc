#include "picture.h"

#include <algorithm>
#include <cmath>

namespace {

constexpr int kThumbnailSide = 320;

// The source pixels one target pixel covers along one axis: first, and a
// weight for each from there. The weights add up to 1.
struct Span {
    int first;
    std::vector<float> weights;
};

std::vector<Span> spans(int from, int to) {
    const double step = double(from) / to;
    std::vector<Span> out(to);
    for (int i = 0; i < to; i++) {
        const double begin = i * step, end = (i + 1) * step;
        Span& s = out[i];
        s.first = std::min(int(begin), from - 1);
        const int last = std::clamp(int(std::ceil(end)), s.first + 1, from);
        for (int p = s.first; p < last; p++) {
            const double covered = std::min(end, p + 1.0) - std::max(begin, double(p));
            s.weights.push_back(float(std::max(covered, 0.0) / step));
        }
    }
    return out;
}

// A rectangle of whole pixels inside a picture.
struct Rect {
    int x, y, width, height;
};

Picture shrink_rect(const Picture& source, Rect r, Size to) {
    Picture out(to.width, to.height);
    const std::vector<Span> columns = spans(r.width, to.width), rows = spans(r.height, to.height);
    std::vector<float> sums(size_t(to.width) * 3);
    for (int y = 0; y < to.height; y++) {
        std::fill(sums.begin(), sums.end(), 0.f);
        for (size_t j = 0; j < rows[y].weights.size(); j++) {
            const uint8_t* line = &source.rgb[(size_t(r.y + rows[y].first + int(j)) * source.width + r.x) * 3];
            for (int x = 0; x < to.width; x++) {
                float sum[3] = {0, 0, 0};
                const uint8_t* p = line + size_t(columns[x].first) * 3;
                for (float w : columns[x].weights) {
                    for (int c = 0; c < 3; c++) sum[c] += w * p[c];
                    p += 3;
                }
                for (int c = 0; c < 3; c++) sums[size_t(x) * 3 + c] += rows[y].weights[j] * sum[c];
            }
        }
        uint8_t* to_line = &out.rgb[size_t(y) * to.width * 3];
        for (size_t i = 0; i < sums.size(); i++) to_line[i] = uint8_t(std::clamp(sums[i] + 0.5f, 0.f, 255.f));
    }
    return out;
}

}  // namespace

Size fit(int width, int height, int max_width, int max_height) {
    const double scale = std::min({1.0, double(max_width) / width, double(max_height) / height});
    return {std::max(1, int(std::lround(width * scale))), std::max(1, int(std::lround(height * scale)))};
}

Picture shrink(const Picture& source, Size to) {
    return shrink_rect(source, {0, 0, source.width, source.height}, to);
}

Picture thumbnail(const Picture& source, const Box& box) {
    const float grow_x = (box.right - box.left) * 0.1f, grow_y = (box.bottom - box.top) * 0.1f;
    const int x0 = std::clamp(int(std::floor((box.left - grow_x) * source.width)), 0, source.width - 1);
    const int y0 = std::clamp(int(std::floor((box.top - grow_y) * source.height)), 0, source.height - 1);
    const int x1 = std::clamp(int(std::ceil((box.right + grow_x) * source.width)), x0 + 1, source.width);
    const int y1 = std::clamp(int(std::ceil((box.bottom + grow_y) * source.height)), y0 + 1, source.height);
    const Rect r{x0, y0, x1 - x0, y1 - y0};
    return shrink_rect(source, r, fit(r.width, r.height, kThumbnailSide, kThumbnailSide));
}
