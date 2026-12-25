// What the sidecar reads out of an Annex-B stream itself, before libavcodec
// sees a byte: the NAL units, and the picture size in the parameter sets.
#pragma once

#include <cstddef>
#include <cstdint>
#include <optional>
#include <vector>

// A piece of the request's payload; it does not own the bytes.
struct Bytes {
    const uint8_t* data;
    size_t size;
};

// The NAL units of an Annex-B stream, without their start codes and the
// zero bytes between them. Bytes before the first start code are left out.
std::vector<Bytes> split_annexb(Bytes stream);

// What an SPS says about the pictures that follow it. The size is the coded
// size, before the cropping window.
struct SpsInfo {
    uint64_t width, height;
    uint64_t bit_depth;  // the larger one of luma and chroma
    bool interlaced;     // H.264: pictures may be coded as fields
};

// Reads an SPS NAL unit, its header included; nothing when it ends early or
// a value is out of the standard's range.
std::optional<SpsInfo> read_h264_sps(Bytes nal);
std::optional<SpsInfo> read_h265_sps(Bytes nal);
