// NanoDet-Plus-m at 320 px on ncnn (ADR-0025, decision 3), with the input
// and the post-processing of the bench (tools/sizing/detect/runner.py).
#pragma once

#include <net.h>

#include <string>
#include <vector>

#include "picture.h"

// The lowest score that is reported, as on the bench.
constexpr float kMinScore = 0.2f;

struct Detection {
    int label;  // an index into class_names()
    float score;
    Box box;
};

const std::vector<const char*>& class_names();

// The steps around the model, apart for the tests.
namespace nanodet {

// Where a picture lies in the model's square input: scaled, centred.
struct Letterbox {
    double scale;
    int width, height, x, y;
};
Letterbox letterbox(int width, int height);

// The input: the picture resized into its letterbox, normalised.
ncnn::Mat model_input(const Picture& picture, const Letterbox& l);

// The detections in the output, for a picture of width x height: boxes from
// the grid, overlaps suppressed, highest score first.
std::vector<Detection> read_output(const ncnn::Mat& out, const Letterbox& l, int width, int height);

}  // namespace nanodet

class NanoDet {
public:
    // Reads prefix.param and prefix.bin. Throws std::runtime_error.
    explicit NanoDet(const std::string& prefix);

    // The objects in a picture, highest score first. Throws std::bad_alloc
    // or std::runtime_error when the model does not run.
    std::vector<Detection> detect(const Picture& picture) const;

private:
    ncnn::Net net_;
};
