#include "bitstream.h"

#include <algorithm>

namespace {

// Reads the bits of a NAL unit's payload, without the emulation prevention
// bytes. Past the end it gives zeros and remembers it (ok()).
class BitReader {
public:
    explicit BitReader(Bytes nal) {
        payload_.reserve(nal.size);
        int zeros = 0;
        for (size_t i = 0; i < nal.size; i++) {
            if (zeros >= 2 && nal.data[i] == 3) {
                zeros = 0;
                continue;
            }
            zeros = nal.data[i] == 0 ? zeros + 1 : 0;
            payload_.push_back(nal.data[i]);
        }
    }

    bool ok() const { return ok_; }

    uint64_t bits(int n) {
        uint64_t v = 0;
        for (; n > 0; n--) v = v << 1 | bit();
        return v;
    }

    void skip(int n) { bits(n); }  // n up to 64, or the value does not matter

    // Exp-Golomb codes, unsigned and signed. The standards allow up to 31
    // zeros in front; for more, libavcodec would go on at another bit.
    uint64_t ue() {
        int zeros = 0;
        while (ok_ && bit() == 0) {
            if (++zeros > 31) ok_ = false;
        }
        return ok_ ? (uint64_t(1) << zeros) - 1 + bits(zeros) : 0;
    }

    int64_t se() {
        const uint64_t k = ue();
        return k & 1 ? int64_t(k / 2 + 1) : -int64_t(k / 2);
    }

private:
    uint64_t bit() {
        if (position_ >= payload_.size() * 8) {
            ok_ = false;
            return 0;
        }
        const uint64_t b = payload_[position_ / 8] >> (7 - position_ % 8) & 1;
        position_++;
        return b;
    }

    std::vector<uint8_t> payload_;
    size_t position_ = 0;
    bool ok_ = true;
};

// The list of libavcodec's h264_ps.c, not the standard's: what counts is that
// both read the same fields. detect/build.sh compares the two.
bool has_chroma_fields(uint64_t profile_idc) {
    static constexpr uint64_t profiles[] = {100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 144};
    return std::find(std::begin(profiles), std::end(profiles), profile_idc) != std::end(profiles);
}

void skip_scaling_list(BitReader& r, int size) {
    int64_t last = 8, next = 8;
    for (int i = 0; i < size && next != 0; i++) {
        next = (last + r.se() + 256) % 256;
        if (next != 0) last = next;
    }
}

// profile_tier_level() of H.265, 7.3.3.
void skip_profile_tier_level(BitReader& r, int sub_layers) {
    r.skip(88);
    r.skip(8);
    if (sub_layers == 0) return;
    bool profile[8], level[8];
    for (int i = 0; i < 8; i++) {  // the unused ones are reserved bits
        profile[i] = r.bits(1);
        level[i] = r.bits(1);
    }
    for (int i = 0; i < sub_layers; i++) {
        if (profile[i]) r.skip(88);
        if (level[i]) r.skip(8);
    }
}

std::optional<SpsInfo> checked(const BitReader& r, uint64_t width, uint64_t height, uint64_t luma, uint64_t chroma, bool interlaced) {
    if (!r.ok() || width == 0 || height == 0 || luma > 6 || chroma > 6) return std::nullopt;
    return SpsInfo{width, height, 8 + std::max(luma, chroma), interlaced};
}

}  // namespace

std::vector<Bytes> split_annexb(Bytes stream) {
    std::vector<Bytes> nals;
    const uint8_t* const end = stream.data + stream.size;
    const uint8_t code[] = {0, 0, 1};
    const uint8_t* at = std::search(stream.data, end, code, code + 3);
    while (at != end) {
        const uint8_t* const begin = at + 3;
        at = std::search(begin, end, code, code + 3);
        const uint8_t* stop = at;
        while (stop != begin && stop[-1] == 0) stop--;
        if (stop != begin) nals.push_back({begin, size_t(stop - begin)});
    }
    return nals;
}

std::optional<SpsInfo> read_h264_sps(Bytes nal) {
    BitReader r(nal);
    r.skip(8);  // the NAL header
    const uint64_t profile = r.bits(8);
    r.skip(16);  // constraints, level
    r.ue();      // the SPS's id
    uint64_t luma = 0, chroma = 0;
    if (has_chroma_fields(profile)) {
        const uint64_t format = r.ue();
        if (format > 3) return std::nullopt;
        if (format == 3) r.skip(1);
        luma = r.ue();
        chroma = r.ue();
        r.skip(1);
        if (r.bits(1)) {
            for (int i = 0; i < (format == 3 ? 12 : 8); i++) {
                if (r.bits(1)) skip_scaling_list(r, i < 6 ? 16 : 64);
            }
        }
    }
    r.ue();  // log2_max_frame_num
    const uint64_t order = r.ue();
    if (order > 2) return std::nullopt;
    if (order == 0) r.ue();
    if (order == 1) {
        r.skip(1);
        r.se();
        r.se();
        const uint64_t cycle = r.ue();
        if (cycle > 255) return std::nullopt;
        for (uint64_t i = 0; i < cycle; i++) r.se();
    }
    r.ue();     // max_num_ref_frames
    r.skip(1);  // gaps_in_frame_num
    const uint64_t width = (r.ue() + 1) * 16;
    const uint64_t map_units = (r.ue() + 1) * 16;
    const bool interlaced = r.bits(1) == 0;  // frame_mbs_only_flag
    return checked(r, width, interlaced ? map_units * 2 : map_units, luma, chroma, interlaced);
}

std::optional<SpsInfo> read_h265_sps(Bytes nal) {
    BitReader r(nal);
    r.skip(16);  // the NAL header
    r.skip(4);   // the VPS's id
    const int sub_layers = int(r.bits(3));
    if (sub_layers > 6) return std::nullopt;
    r.skip(1);
    skip_profile_tier_level(r, sub_layers);
    r.ue();  // the SPS's id
    const uint64_t format = r.ue();
    if (format > 3) return std::nullopt;
    if (format == 3) r.skip(1);
    const uint64_t width = r.ue(), height = r.ue();
    if (r.bits(1)) {  // the conformance window
        for (int i = 0; i < 4; i++) r.ue();
    }
    const uint64_t luma = r.ue(), chroma = r.ue();
    return checked(r, width, height, luma, chroma, false);
}
