// The built-in pictures: one synthetic scene as an H.264 keyframe, an H.265
// keyframe and a JPEG (testdata/README.md).
#pragma once

#include <string>

#include "nanodet.h"

// Decodes and judges all three with the code a request uses. The reason it
// failed, or nothing.
std::string self_test(const NanoDet& model);
