#include "wire.h"

#include <errno.h>
#include <unistd.h>

#include <algorithm>
#include <cstdio>

namespace {

constexpr uint32_t kHeader = 12, kMaxPayload = 8 << 20;

// Reads size bytes, or fewer when stdin ends.
size_t read_up_to(uint8_t* to, size_t size) {
    size_t got = 0;
    while (got < size) {
        const ssize_t n = read(STDIN_FILENO, to + got, size - got);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) break;
        got += size_t(n);
    }
    return got;
}

void read_all(uint8_t* to, size_t size) {
    if (read_up_to(to, size) != size) throw BadStream{false, "stdin ended inside a request"};
}

uint32_t big_endian(const uint8_t* p) { return uint32_t(p[0]) << 24 | uint32_t(p[1]) << 16 | uint32_t(p[2]) << 8 | p[3]; }

void append_big_endian(std::vector<uint8_t>& to, uint32_t v) {
    for (int shift = 24; shift >= 0; shift -= 8) to.push_back(uint8_t(v >> shift));
}

// The header's fields after the id.
struct Header {
    uint8_t type, codec, limit, crop;
    uint32_t reserved;
};

Request parse(uint32_t id, const Header& h, std::vector<uint8_t> payload) {
    const auto bad = [id](std::string message) { return BadRequest{id, std::move(message)}; };
    if (id == 0) return bad("id 0");
    if (h.reserved != 0) return bad("reserved bytes are not 0");
    if (h.type == 2) {
        if (h.codec || h.limit || h.crop || !payload.empty()) return bad("a self-test takes no codec, limit, crop class or payload");
        return SelfTestRequest{id};
    }
    if (h.type != 1) return bad("unknown type " + std::to_string(h.type));
    if (h.codec < 1 || h.codec > 3) return bad("unknown codec " + std::to_string(h.codec));
    if (h.limit < 1 || h.limit > 2) return bad("unknown size limit " + std::to_string(h.limit));
    if (h.crop > class_names().size()) return bad("no class " + std::to_string(h.crop));
    if (payload.empty()) return bad("no payload");
    const std::optional<int> label = h.crop ? std::optional<int>(h.crop - 1) : std::nullopt;
    return DetectRequest{id, Codec(h.codec), h.limit == 1 ? kSubStream : kFull, label, std::move(payload)};
}

std::string number(float v) {  // 4 decimals; the C locale is never changed
    char text[32];
    std::snprintf(text, sizeof text, "%.4f", double(v));
    return text;
}

std::string quoted(const std::string& s) {
    std::string out = "\"";
    for (const char c : s) {
        if (c == '"' || c == '\\') out += '\\';
        out += c >= 0x20 && c < 0x7F ? c : '?';  // our own texts are ASCII
    }
    return out + '"';
}

std::string head(uint32_t id, const char* status) { return "{\"id\":" + std::to_string(id) + ",\"status\":" + quoted(status); }

template <class Items, class Text>
std::string list(const Items& items, Text text) {
    std::string out = "[";
    for (const auto& item : items) {
        if (out.size() > 1) out += ',';
        out += text(item);
    }
    return out + ']';
}

}  // namespace

std::optional<Request> read_request() {
    uint8_t head[4];
    const size_t got = read_up_to(head, sizeof head);
    if (got == 0) return std::nullopt;
    if (got < sizeof head) throw BadStream{false, "stdin ended inside a request"};
    const uint32_t length = big_endian(head);
    if (length < kHeader || length > kHeader + kMaxPayload) throw BadStream{true, "a request of " + std::to_string(length) + " bytes"};

    uint8_t h[kHeader];
    read_all(h, sizeof h);
    std::vector<uint8_t> payload(length - kHeader);
    read_all(payload.data(), payload.size());
    return parse(big_endian(h), {h[4], h[5], h[6], h[7], big_endian(h + 8)}, std::move(payload));
}

bool write_answer(const std::string& json, const std::vector<uint8_t>& crop) {
    std::vector<uint8_t> frame;
    frame.reserve(8 + json.size() + crop.size());
    append_big_endian(frame, uint32_t(4 + json.size() + crop.size()));
    append_big_endian(frame, uint32_t(json.size()));
    frame.insert(frame.end(), json.begin(), json.end());
    frame.insert(frame.end(), crop.begin(), crop.end());
    for (size_t sent = 0; sent < frame.size();) {
        const ssize_t n = write(STDOUT_FILENO, frame.data() + sent, frame.size() - sent);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) return false;
        sent += size_t(n);
    }
    return true;
}

std::string ready_json(const std::string& version, const std::string& model, const Confinement& c) {
    const std::string confined = c.confined ? "true" : "false";
    return head(0, "ready") + ",\"protocol\":" + std::to_string(kProtocol) + ",\"version\":" + quoted(version) + ",\"model\":" + quoted(model) +
           ",\"codecs\":[\"h264\",\"h265\",\"jpeg\"],\"classes\":" + list(class_names(), [](const char* n) { return quoted(n); }) +
           ",\"min_score\":" + number(kMinScore) + ",\"confinement\":{\"no_new_privs\":" + confined + ",\"landlock\":" + std::to_string(c.landlock) +
           ",\"seccomp\":" + confined + "}}";
}

std::string ok_json(uint32_t id) { return head(id, "ok") + "}"; }

std::string failure_json(uint32_t id, const char* status, const char* code, const std::string& message) {
    return head(id, status) + ",\"code\":" + quoted(code) + ",\"message\":" + quoted(message) + "}";
}

std::string detections_json(uint32_t id, const Picture& picture, const std::vector<Detection>& detections, const std::optional<Crop>& crop) {
    std::string out = head(id, "ok") + ",\"width\":" + std::to_string(picture.width) + ",\"height\":" + std::to_string(picture.height) +
                      ",\"detections\":" + list(detections, [](const Detection& d) {
                          const float box[] = {d.box.left, d.box.top, d.box.right, d.box.bottom};
                          return "{\"class\":" + quoted(class_names()[size_t(d.label)]) + ",\"score\":" + number(d.score) + ",\"box\":" + list(box, number) + "}";
                      });
    if (crop) {
        out += ",\"crop\":{\"detection\":" + std::to_string(crop->detection) + ",\"width\":" + std::to_string(crop->picture.width) +
               ",\"height\":" + std::to_string(crop->picture.height) + "}";
    }
    return out + "}";
}
