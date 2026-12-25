#include <turbojpeg.h>

#include <memory>
#include <new>

#include "decode.h"

namespace {

// A progressive JPEG may repeat its scans at next to no cost in bytes, each
// one a pass over the whole picture. Encoders write about ten.
constexpr int kMaxScans = 100;

struct Destroy {
    void operator()(void* h) const { tj3Destroy(h); }
};

Refusal failed(tjhandle h) { return {"decode_failed", std::string("jpeg: ") + tj3GetErrorStr(h)}; }

}  // namespace

Decoded decode_jpeg(Bytes payload, const Limit& limit) {
    const std::unique_ptr<void, Destroy> owner(tj3Init(TJINIT_DECOMPRESS));
    const tjhandle h = owner.get();
    if (!h) throw std::bad_alloc();
    // A warning is damaged data that libjpeg would paint over with grey.
    if (tj3Set(h, TJPARAM_STOPONWARNING, 1) || tj3Set(h, TJPARAM_SCANLIMIT, kMaxScans)) return failed(h);

    if (tj3DecompressHeader(h, payload.data, payload.size)) return failed(h);
    const int width = tj3Get(h, TJPARAM_JPEGWIDTH), height = tj3Get(h, TJPARAM_JPEGHEIGHT);
    if (width <= 0 || height <= 0) return Refusal{"decode_failed", "jpeg: no picture size"};
    if (const auto no = refuse_size("jpeg", uint64_t(width), uint64_t(height), limit)) return *no;
    const int space = tj3Get(h, TJPARAM_COLORSPACE);
    if (space != TJCS_YCbCr && space != TJCS_GRAY) return Refusal{"unsupported", "jpeg: neither grey nor YCbCr"};
    if (tj3Get(h, TJPARAM_PRECISION) != 8 || tj3Get(h, TJPARAM_LOSSLESS) == 1) {
        return Refusal{"unsupported", "jpeg: more than 8 bits, or lossless"};
    }

    Picture out(width, height);
    if (tj3Decompress8(h, payload.data, payload.size, out.rgb.data(), 0, TJPF_RGB)) return failed(h);
    return out;
}
