#include "selftest.h"

#include <cmath>
#include <cstdlib>

#include "decode.h"
#include "fixtures.h"

namespace {

struct Fixture {
    const char* name;
    Codec codec;
    Bytes bytes;
};
const Fixture kFixtures[] = {
    {"h264", Codec::h264, {person_h264, sizeof person_h264}},
    {"h265", Codec::h265, {person_h265, sizeof person_h265}},
    {"jpeg", Codec::jpeg, {person_jpg, sizeof person_jpg}},
};

// What testdata/draw.py painted: the door and the window.
struct Patch {
    int x, y, rgb[3];
};
constexpr Patch kPatches[] = {{95, 150, {96, 66, 44}}, {495, 110, {60, 90, 130}}};
constexpr int kColourTolerance = 8;

// What the model says about the person there: 0.855 to 0.857 on the bench.
constexpr float kScore = 0.856f, kScoreTolerance = 0.03f, kBoxTolerance = 0.02f;
constexpr Box kPerson{0.384f, 0.118f, 0.549f, 0.946f};

bool near(float a, float b, float tolerance) { return std::fabs(a - b) <= tolerance; }

std::string check(const NanoDet& model, const Fixture& f) {
    const Decoded decoded = decode(f.codec, f.bytes, kSubStream);
    if (const Refusal* no = std::get_if<Refusal>(&decoded)) return no->message;
    const Picture& p = std::get<Picture>(decoded);
    if (p.width != 640 || p.height != 360) return "another size";
    for (const Patch& patch : kPatches) {
        for (int c = 0; c < 3; c++) {
            if (std::abs(p.rgb[size_t(patch.y * p.width + patch.x) * 3 + size_t(c)] - patch.rgb[c]) > kColourTolerance) return "other colours";
        }
    }
    const std::vector<Detection> found = model.detect(p);
    if (found.empty() || found[0].label != 0) return "no person found";
    const Detection& d = found[0];
    if (!near(d.score, kScore, kScoreTolerance)) return "another score: " + std::to_string(d.score);
    if (!near(d.box.left, kPerson.left, kBoxTolerance) || !near(d.box.top, kPerson.top, kBoxTolerance) ||
        !near(d.box.right, kPerson.right, kBoxTolerance) || !near(d.box.bottom, kPerson.bottom, kBoxTolerance)) {
        return "another box";
    }
    return "";
}

}  // namespace

std::string self_test(const NanoDet& model) {
    for (const Fixture& f : kFixtures) {
        if (const std::string failure = check(model, f); !failure.empty()) return std::string(f.name) + ": " + failure;
    }
    return "";
}
