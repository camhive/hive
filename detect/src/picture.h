// The decoded picture and what is done to its pixels. No library in here:
// plain functions of their arguments.
#pragma once

#include <cstdint>
#include <vector>

// Packed 8-bit RGB, rows from top to bottom, no padding.
struct Picture {
    int width = 0;
    int height = 0;
    std::vector<uint8_t> rgb;

    Picture() = default;
    Picture(int w, int h) : width(w), height(h), rgb(size_t(w) * size_t(h) * 3) {}
};

// A box in fractions of the picture: 0 is left or top, 1 right or bottom.
struct Box {
    float left, top, right, bottom;
};

// The size of width x height scaled down, never up, to fit max_width x
// max_height with its aspect kept; at least 1 x 1.
struct Size {
    int width, height;
};
Size fit(int width, int height, int max_width, int max_height);

// Scales a picture down by area averaging: every target pixel is the mean of
// the source area it covers.
Picture shrink(const Picture& source, Size to);

// The thumbnail of a box (docs/protocol/detect.md, "crop"): grown by a fifth,
// cut at the edges, at most 320 pixels on its long side.
Picture thumbnail(const Picture& source, const Box& box);
