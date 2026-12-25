// camhive-detect: decodes one keyframe or JPEG at a time and names the
// objects in it. Protocol and exit codes: docs/protocol/detect.md. Why it is
// a process of its own and how it is confined: ADR-0025.

#include <signal.h>
#include <sys/resource.h>

#include <algorithm>
#include <cstdio>
#include <exception>
#include <stdexcept>

#include "confine.h"
#include "selftest.h"
#include "wire.h"

namespace {

enum Exit { kDone = 0, kNoStart = 1, kBadStream = 2, kInternal = 3 };

constexpr int kNice = 10;

// The best detection of the asked class; detections are sorted by score.
std::optional<Crop> crop_of(const Picture& picture, const std::vector<Detection>& detections, std::optional<int> label) {
    const auto best = std::find_if(detections.begin(), detections.end(), [&](const Detection& d) { return !label || d.label == *label; });
    if (best == detections.end()) return std::nullopt;
    return Crop{size_t(best - detections.begin()), thumbnail(picture, best->box)};
}

bool answer(const NanoDet&, const BadRequest& r) { return write_answer(failure_json(r.id, "error", "bad_request", r.message)); }

bool answer(const NanoDet& model, const SelfTestRequest& r) {
    const std::string failure = self_test(model);
    return write_answer(failure.empty() ? ok_json(r.id) : failure_json(r.id, "error", "self_test_failed", failure));
}

bool answer(const NanoDet& model, const DetectRequest& r) {
    const Decoded decoded = decode(r.codec, {r.payload.data(), r.payload.size()}, r.limit);
    if (const Refusal* no = std::get_if<Refusal>(&decoded)) return write_answer(failure_json(r.id, "no_decision", no->code, no->message));
    const Picture& picture = std::get<Picture>(decoded);
    const std::vector<Detection> detections = model.detect(picture);
    const std::optional<Crop> crop = crop_of(picture, detections, r.crop_label);
    return write_answer(detections_json(r.id, picture, detections, crop), crop ? crop->picture.rgb : std::vector<uint8_t>());
}

int serve(const NanoDet& model) {
    uint32_t id = 0;  // of the request in work
    try {
        while (const std::optional<Request> request = read_request()) {
            id = std::visit([](const auto& r) { return r.id; }, *request);
            if (!std::visit([&](const auto& r) { return answer(model, r); }, *request)) return kDone;  // the client is gone
            id = 0;
        }
        return kDone;
    } catch (const BadStream& e) {
        std::fprintf(stderr, "camhive-detect: %s\n", e.message.c_str());
        if (e.answer) write_answer(failure_json(0, "error", "bad_length", e.message));
        return kBadStream;
    } catch (const std::exception& e) {
        std::fprintf(stderr, "camhive-detect: %s\n", e.what());
        write_answer(failure_json(id, "error", "internal", e.what()));
        return kInternal;
    }
}

}  // namespace

int main(int argc, char** argv) {
    const std::string argument = argc == 2 ? argv[1] : "";
    if (argument == "--version") {
        std::printf("camhive-detect %s protocol %d\n", DETECT_VERSION, kProtocol);
        return kDone;
    }
    if (argument.empty() || argument[0] == '-') {
        std::fprintf(stderr, "usage: camhive-detect MODEL (the path without .param and .bin)\n");
        return kNoStart;
    }
    if (getpriority(PRIO_PROCESS, 0) < kNice) setpriority(PRIO_PROCESS, 0, kNice);  // recording goes first
    signal(SIGPIPE, SIG_IGN);  // a client that is gone is a normal end, not a crash
    try {
        const NanoDet model(argument);
        // Also opens what the libraries open on first use, such as the CPU's
        // description in /proc: after confine() they could not.
        if (const std::string failure = self_test(model); !failure.empty()) throw std::runtime_error("self-test: " + failure);
        const Confinement c = confine();
        // Again under the filter: a C library or a kernel for which decoding
        // or inference needs a call that is denied shows here, not in service.
        if (const std::string failure = self_test(model); !failure.empty()) throw std::runtime_error("self-test, confined: " + failure);
        if (!write_answer(ready_json(DETECT_VERSION, argument.substr(argument.rfind('/') + 1), c))) return kDone;
        return serve(model);
    } catch (const std::exception& e) {
        std::fprintf(stderr, "camhive-detect: %s\n", e.what());
        return kNoStart;
    }
}
