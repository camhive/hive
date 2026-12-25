// The frames of docs/protocol/detect.md on stdin and stdout.
#pragma once

#include <cstdint>
#include <optional>
#include <string>
#include <variant>
#include <vector>

#include "confine.h"
#include "decode.h"
#include "nanodet.h"

constexpr int kProtocol = 1;

struct SelfTestRequest {
    uint32_t id;
};
struct DetectRequest {
    uint32_t id;
    Codec codec;
    Limit limit;
    std::optional<int> crop_label;  // nothing: the best box of any class
    std::vector<uint8_t> payload;
};
// A request read to its end that asks for something that does not exist.
struct BadRequest {
    uint32_t id;
    std::string message;
};
using Request = std::variant<DetectRequest, SelfTestRequest, BadRequest>;

// The stream cannot be followed any further.
struct BadStream {
    bool answer;  // a length out of range is answered, an early end is not
    std::string message;
};

// Reads the next request; nothing when stdin ended between two. Throws
// BadStream.
std::optional<Request> read_request();

// Writes one answer frame. False when nobody reads any more.
bool write_answer(const std::string& json, const std::vector<uint8_t>& crop = {});

// The JSON texts.
std::string ready_json(const std::string& version, const std::string& model, const Confinement& c);
std::string ok_json(uint32_t id);
std::string failure_json(uint32_t id, const char* status, const char* code, const std::string& message);
struct Crop {
    size_t detection;
    Picture picture;
};
std::string detections_json(uint32_t id, const Picture& picture, const std::vector<Detection>& detections, const std::optional<Crop>& crop);
