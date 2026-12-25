// The one line per check that the test programs print.
#pragma once

#include <stdio.h>
#include <unistd.h>

inline int failures = 0;

inline void line(bool good, const char* what, const char* detail) {
    char text[300];
    const int n = snprintf(text, sizeof text, "%s %s (%s)\n", good ? "ok" : "FAIL", what, detail);
    if (write(1, text, size_t(n)) != n) _exit(2);
    failures += !good;
}
