// From a request's payload to a picture.
#pragma once

#include <optional>
#include <string>
#include <variant>

#include "bitstream.h"
#include "picture.h"

enum class Codec : uint8_t { h264 = 1, h265 = 2, jpeg = 3 };

// The largest picture a request accepts, in either orientation.
struct Limit {
    int long_side, short_side;
    bool allows(uint64_t width, uint64_t height) const {
        return width <= uint64_t(width >= height ? long_side : short_side) &&
               height <= uint64_t(width >= height ? short_side : long_side);
    }
    int pixels() const { return long_side * short_side; }
};
constexpr Limit kSubStream{1920, 1088}, kFull{3840, 2160};

// Why a picture cannot be judged: a code of docs/protocol/detect.md
// ("no_decision") and a text for the log.
struct Refusal {
    const char* code;
    std::string message;
};

// Whether a picture of this size is refused, by the limit or as too small.
std::optional<Refusal> refuse_size(const std::string& codec, uint64_t width, uint64_t height, const Limit& limit);

using Decoded = std::variant<Picture, Refusal>;

// Decodes one picture; nothing is kept for the next one. Throws
// std::bad_alloc when memory runs out.
Decoded decode(Codec codec, Bytes payload, const Limit& limit);

// The parts, by library.
Decoded decode_video(Codec codec, Bytes payload, const Limit& limit);  // libavcodec
Decoded decode_jpeg(Bytes payload, const Limit& limit);                // libjpeg-turbo
