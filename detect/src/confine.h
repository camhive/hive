// The box the sidecar puts itself into before it reads camera data
// (ADR-0025, decision 7). One implementation per platform.
#pragma once

struct Confinement {
    bool confined = false;  // false only in the AddressSanitizer build
    int landlock = 0;       // the kernel's Landlock ABI version, 0 without it
};

// Gives up, for good and for this process: files, sockets, new programs, new
// processes, executable memory, every descriptor but 0, 1 and 2, and core
// dumps. Everything the program and its libraries open lazily must be open
// before. The calls code that took over the process would want end it with
// SIGSYS, others fail with EPERM. Throws std::system_error when a part of it does not hold; the
// caller must not go on then.
Confinement confine();

#ifdef __linux__
// The two parts of it, for the tests; both need PR_SET_NO_NEW_PRIVS first.
int deny_files();    // Landlock; returns its ABI version, 0 without it
void deny_calls();   // seccomp
#endif
