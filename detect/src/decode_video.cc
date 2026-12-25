extern "C" {
#include <libavcodec/avcodec.h>
#include <libavutil/pixdesc.h>
}

#include <algorithm>
#include <cmath>
#include <memory>
#include <new>

#include "decode.h"

namespace {

// More slices than any level of the two standards allows for a picture of
// our sizes. libavcodec allocates for every NAL unit before it reads one.
constexpr size_t kMaxNals = 700;

// What a NAL unit is to a keyframe.
enum class Part { other, sps, parameter_set, slice };

struct Syntax {
    AVCodecID id;
    const char* name;
    size_t header;  // bytes
    int parameter_sets;
    Part (*part)(const uint8_t* header);
    std::optional<SpsInfo> (*read_sps)(Bytes);
};

Part h264_part(const uint8_t* header) {
    switch (header[0] & 0x1F) {
        case 5: return Part::slice;  // IDR
        case 7: return Part::sps;
        case 8: return Part::parameter_set;  // PPS
        default: return Part::other;
    }
}

Part h265_part(const uint8_t* header) {
    const int type = header[0] >> 1 & 0x3F, layer = (header[0] & 1) << 5 | header[1] >> 3;
    if (layer != 0) return Part::other;          // the second layer of a scalable or stereo stream
    if (type >= 16 && type <= 21) return Part::slice;  // BLA, IDR, CRA
    if (type == 33) return Part::sps;
    return type == 32 || type == 34 ? Part::parameter_set : Part::other;  // VPS, PPS
}

constexpr Syntax kH264{AV_CODEC_ID_H264, "h264", 1, 1, h264_part, read_h264_sps};
constexpr Syntax kH265{AV_CODEC_ID_HEVC, "h265", 2, 2, h265_part, read_h265_sps};

struct Free {
    void operator()(AVCodecContext* c) const { avcodec_free_context(&c); }
    void operator()(AVPacket* p) const { av_packet_free(&p); }
    void operator()(AVFrame* f) const { av_frame_free(&f); }
};
template <class T>
using Owned = std::unique_ptr<T, Free>;

template <class T>
Owned<T> allocated(T* p) {
    if (!p) throw std::bad_alloc();
    return Owned<T>(p);
}

// The parts of one keyframe out of an access unit, sizes checked.
std::variant<std::vector<Bytes>, Refusal> keyframe_parts(const Syntax& s, Bytes payload, const Limit& limit) {
    const std::string name = s.name;
    std::vector<Bytes> kept;
    int slices = 0, sps = 0, other_sets = 0;
    for (const Bytes& nal : split_annexb(payload)) {
        if (nal.size <= s.header) continue;
        const Part part = s.part(nal.data);
        if (part == Part::other) continue;
        if (part == Part::sps) {
            const std::optional<SpsInfo> info = s.read_sps(nal);
            if (!info) return Refusal{"decode_failed", name + ": unreadable SPS"};
            if (const auto no = refuse_size(name, info->width, info->height, limit)) return *no;
            if (info->bit_depth != 8) return Refusal{"unsupported", name + ": " + std::to_string(info->bit_depth) + " bits per sample"};
            // The second field of a keyframe is not a keyframe slice: a picture
            // of fields would be judged with every other line missing.
            if (info->interlaced) return Refusal{"unsupported", name + ": interlaced"};
        }
        slices += part == Part::slice;
        sps += part == Part::sps;
        other_sets += part == Part::parameter_set;
        kept.push_back(nal);
        if (kept.size() > kMaxNals) return Refusal{"decode_failed", name + ": too many NAL units"};
    }
    if (slices == 0) return Refusal{"not_keyframe", name + ": no keyframe slice"};
    if (sps == 0 || other_sets < s.parameter_sets) return Refusal{"not_keyframe", name + ": a parameter set is missing"};
    return kept;
}

Owned<AVPacket> packet_of(const std::vector<Bytes>& nals) {
    size_t size = 0;
    for (const Bytes& n : nals) size += 4 + n.size;
    Owned<AVPacket> packet = allocated(av_packet_alloc());
    if (av_new_packet(packet.get(), int(size)) < 0) throw std::bad_alloc();
    uint8_t* to = packet->data;
    for (const Bytes& n : nals) {
        const uint8_t code[] = {0, 0, 0, 1};
        to = std::copy(code, code + 4, to);
        to = std::copy(n.data, n.data + n.size, to);
    }
    return packet;
}

// A fresh decoder for every keyframe: a flush would keep the parameter sets
// of the last camera.
Owned<AVCodecContext> decoder(const Syntax& s, const Limit& limit) {
    const AVCodec* codec = avcodec_find_decoder(s.id);
    Owned<AVCodecContext> context = allocated(avcodec_alloc_context3(codec));
    context->thread_count = 1;
    context->err_recognition = AV_EF_EXPLODE;
    context->max_pixels = limit.pixels();
    const int rc = avcodec_open2(context.get(), codec, nullptr);
    if (rc < 0) throw std::bad_alloc();  // nothing else can fail here
    return context;
}

// YCbCr to RGB with 16 fractional bits. Streams that do not name a matrix
// are taken as BT.601, as FFmpeg's scaler does (and so the bench).
struct Matrix {
    int y_offset, y, r_v, g_u, g_v, b_u;
};

Matrix matrix_of(const AVFrame& f) {
    const bool full = f.color_range == AVCOL_RANGE_JPEG || f.format == AV_PIX_FMT_YUVJ420P || f.format == AV_PIX_FMT_YUVJ422P ||
                      f.format == AV_PIX_FMT_YUVJ444P;
    const bool bt709 = f.colorspace == AVCOL_SPC_BT709;
    const double kr = bt709 ? 0.2126 : 0.299, kb = bt709 ? 0.0722 : 0.114, kg = 1 - kr - kb;
    const double luma = full ? 1 : 255.0 / 219, chroma = full ? 1 : 255.0 / 224;
    const auto fixed = [](double v) { return int(std::lround(v * 65536)); };
    return {full ? 0 : 16,
            fixed(luma),
            fixed(2 * (1 - kr) * chroma),
            fixed(-2 * (1 - kb) * kb / kg * chroma),
            fixed(-2 * (1 - kr) * kr / kg * chroma),
            fixed(2 * (1 - kb) * chroma)};
}

uint8_t clip(int v) { return uint8_t(std::clamp((v + 32768) >> 16, 0, 255)); }

// A stream coded as G, B and R needs no conversion. No camera sends one; the
// parity check against the bench does, to have its pixels unchanged.
Picture rgb_of_planes(const AVFrame& f) {
    Picture out(f.width, f.height);
    uint8_t* to = out.rgb.data();
    for (int y = 0; y < f.height; y++) {
        const uint8_t* line[3];
        for (int c = 0; c < 3; c++) line[c] = f.data[c] + ptrdiff_t(y) * f.linesize[c];
        for (int x = 0; x < f.width; x++) {
            for (const int plane : {2, 0, 1}) *to++ = line[plane][x];
        }
    }
    return out;
}

Decoded rgb_of(const Syntax& s, const AVFrame& f) {
    if (f.format == AV_PIX_FMT_GBRP) return rgb_of_planes(f);
    const AVPixFmtDescriptor* d = av_pix_fmt_desc_get(AVPixelFormat(f.format));
    const bool grey = d && d->nb_components == 1;
    if (!d || d->comp[0].depth != 8 || (d->flags & AV_PIX_FMT_FLAG_RGB) || !(grey || d->flags & AV_PIX_FMT_FLAG_PLANAR)) {
        return Refusal{"unsupported", std::string(s.name) + ": pixel format " + (d ? d->name : "unknown")};
    }
    const Matrix m = matrix_of(f);
    Picture out(f.width, f.height);
    uint8_t* to = out.rgb.data();
    for (int y = 0; y < f.height; y++) {
        const uint8_t* luma = f.data[0] + ptrdiff_t(y) * f.linesize[0];
        const uint8_t *u = nullptr, *v = nullptr;
        if (!grey) {
            u = f.data[1] + ptrdiff_t(y >> d->log2_chroma_h) * f.linesize[1];
            v = f.data[2] + ptrdiff_t(y >> d->log2_chroma_h) * f.linesize[2];
        }
        for (int x = 0; x < f.width; x++, to += 3) {
            const int l = (luma[x] - m.y_offset) * m.y;
            const int cb = grey ? 0 : u[x >> d->log2_chroma_w] - 128, cr = grey ? 0 : v[x >> d->log2_chroma_w] - 128;
            to[0] = clip(l + m.r_v * cr);
            to[1] = clip(l + m.g_u * cb + m.g_v * cr);
            to[2] = clip(l + m.b_u * cb);
        }
    }
    return out;
}

}  // namespace

Decoded decode_video(Codec codec, Bytes payload, const Limit& limit) {
    const Syntax& s = codec == Codec::h264 ? kH264 : kH265;
    const auto parts = keyframe_parts(s, payload, limit);
    if (const Refusal* r = std::get_if<Refusal>(&parts)) return *r;

    av_log_set_level(AV_LOG_QUIET);
    const Owned<AVPacket> packet = packet_of(std::get<std::vector<Bytes>>(parts));
    const Owned<AVCodecContext> context = decoder(s, limit);
    const Owned<AVFrame> frame = allocated(av_frame_alloc()), extra = allocated(av_frame_alloc());

    int rc = avcodec_send_packet(context.get(), packet.get());
    if (rc >= 0) rc = avcodec_send_packet(context.get(), nullptr);  // the end of the stream brings the picture out
    if (rc >= 0) rc = avcodec_receive_frame(context.get(), frame.get());
    if (rc == AVERROR(ENOMEM)) throw std::bad_alloc();
    if (rc < 0) {
        char text[AV_ERROR_MAX_STRING_SIZE] = "";
        av_strerror(rc, text, sizeof text);
        return Refusal{"decode_failed", std::string(s.name) + ": " + text};
    }
    if (frame->decode_error_flags || frame->flags & AV_FRAME_FLAG_CORRUPT) {
        return Refusal{"decode_failed", std::string(s.name) + ": a part of the picture is missing"};
    }
    if (avcodec_receive_frame(context.get(), extra.get()) != AVERROR_EOF) {
        return Refusal{"decode_failed", std::string(s.name) + ": more than one picture"};
    }
    // The size again: the cropping window is only known now.
    if (const auto no = refuse_size(s.name, uint64_t(frame->width), uint64_t(frame->height), limit)) return *no;
    return rgb_of(s, *frame);
}
