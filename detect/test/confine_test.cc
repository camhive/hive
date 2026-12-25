// Runs the sidecar's own confinement, then tries what it must forbid. Prints
// one line per check and exits with 1 when one does not hold. Started by
// sidecar_test.go. With an argument:
//   files      checks Landlock alone, without seccomp in front
//   deadly     lists the calls that must end the process
//   any other  makes the call of that name; the process must not come back
#include <errno.h>
#include <fcntl.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/prctl.h>
#include <sys/socket.h>
#include <sys/syscall.h>
#include <time.h>
#include <unistd.h>

#include <string>
#include <vector>

#include "../src/confine.h"
#include "check.h"

namespace {

void denied(const char* what, long result, int want = EPERM) {
    line(result == -1 && errno == want, what, result == -1 ? strerror(errno) : "succeeded");
}

void allowed(const char* what, bool worked) { line(worked, what, worked ? "works" : "failed"); }

// Written down here again, not taken from the filter.
const struct {
    const char* name;
    long number;
} kDeadly[] = {
#define CALL(name) {#name, __NR_##name}
    CALL(execve),     CALL(execveat),         CALL(clone),             CALL(clone3),
    CALL(socket),     CALL(connect),          CALL(bind),              CALL(openat),
    CALL(openat2),    CALL(ptrace),           CALL(process_vm_readv),  CALL(process_vm_writev),
    CALL(bpf),        CALL(io_uring_setup),   CALL(mount),             CALL(unshare),
    CALL(setns),      CALL(kexec_load),       CALL(init_module),       CALL(finit_module),
#ifdef __x86_64__
    CALL(fork),       CALL(vfork),            CALL(open),              CALL(creat),
#endif
#undef CALL
};

// Confined, one call that must not return.
int deadly(const std::string& name) {
    confine();
#ifdef __x86_64__
    if (name == "int80") {  // a 32-bit system call: getpid
        long result = 20;
        asm volatile("int $0x80" : "+a"(result) : : "memory");
        line(false, "int 0x80", "came back");
        return 1;
    }
#endif
    for (const auto& call : kDeadly) {
        if (name == call.name) {
            syscall(call.number, 0, 0, 0, 0, 0, 0);
            line(false, call.name, "came back");
        }
    }
    return 1;
}

}  // namespace

int main(int argc, char** argv) {
    char* const none[] = {nullptr};
    if (argc > 1 && std::string(argv[1]) == "deadly") {
        for (const auto& call : kDeadly) printf("%s\n", call.name);
#ifdef __x86_64__
        printf("int80\n");
#endif
        return 0;
    }
    if (argc > 1 && std::string(argv[1]) != "files") return deadly(argv[1]);
    if (argc > 1) {
        if (prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0) return 2;
        if (deny_files() == 0) {
            line(true, "landlock", "this kernel has none");
            return 0;
        }
        denied("open for reading", open("/etc/passwd", O_RDONLY), EACCES);
        denied("open for writing", open("/tmp/camhive-detect-test", O_WRONLY | O_CREAT, 0600), EACCES);
        denied("list a directory", open("/", O_RDONLY | O_DIRECTORY), EACCES);
        denied("execve", execve("/bin/true", none, none), EACCES);
        return failures != 0;
    }

    const int leaked = open("/dev/null", O_RDWR);  // as if the parent had left it open
    void* const page = mmap(nullptr, 4096, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    if (leaked < 3 || page == MAP_FAILED) return 2;
    const Confinement c = confine();
    line(c.confined, "confine", "returned");

    line(prctl(PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0) == -1 && errno == EPERM, "prctl", "denied");
    denied("unlink", unlinkat(AT_FDCWD, "/tmp/camhive-detect-test", 0));
    denied("socketpair", socketpair(AF_UNIX, SOCK_STREAM, 0, new int[2]));
    denied("listen", listen(0, 1));
#ifdef __x86_64__
    denied("getpid, by its x32 number", syscall(0x40000000 | SYS_getpid));
    denied("execve, by its x32 number", syscall(0x40000000 | 520, "/bin/true", none, none));
#endif
    denied("kill", syscall(SYS_kill, 1, 0));
    denied("ioctl", syscall(SYS_ioctl, 0, 0, 0));
    denied("dup", syscall(SYS_dup, 0));
    char byte = 0;
    denied("read from another descriptor", read(leaked, &byte, 1));
    denied("read from stdout", read(1, &byte, 1));
    denied("write to another descriptor", write(leaked, &byte, 1));
    denied("write to stdin", write(0, &byte, 1));
    line(mmap(nullptr, 4096, PROT_READ | PROT_EXEC, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0) == MAP_FAILED && errno == EPERM, "executable mapping",
         "denied");
    denied("make a page executable", mprotect(page, 4096, PROT_READ | PROT_EXEC));

    std::vector<char> large(64 << 20, 1);  // its own mapping
    std::vector<char> small(1000, 1);
    allowed("memory", large.back() + small.back() == 2);
    timespec now = {};
    allowed("the clock, as a system call", syscall(SYS_clock_gettime, CLOCK_MONOTONIC, &now) == 0);
    allowed("read from stdin", read(0, &byte, 1) == 0);  // the test gives an empty one
    return failures != 0;
}
