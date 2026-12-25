#include "decode.h"

namespace {

// In smaller pictures the model sees things that are not there: a JPEG of 16x16
// gave a person at 0.43.
constexpr uint64_t kMinSide = 64;

}  // namespace

std::optional<Refusal> refuse_size(const std::string& codec, uint64_t width, uint64_t height, const Limit& limit) {
    const std::string text = codec + ": " + std::to_string(width) + "x" + std::to_string(height);
    if (!limit.allows(width, height)) return Refusal{"too_large", text};
    if (width < kMinSide || height < kMinSide) return Refusal{"unsupported", text};
    return std::nullopt;
}

Decoded decode(Codec codec, Bytes payload, const Limit& limit) {
    return codec == Codec::jpeg ? decode_jpeg(payload, limit) : decode_video(codec, payload, limit);
}
