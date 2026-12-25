#include <errno.h>
#include <linux/audit.h>
#include <linux/filter.h>
#include <linux/seccomp.h>
#include <stddef.h>
#include <sys/mman.h>
#include <sys/prctl.h>
#include <sys/syscall.h>
#include <unistd.h>

#include <cstdint>
#include <system_error>
#include <vector>

#include "confine.h"

namespace {

#if defined(__x86_64__)
constexpr uint32_t kArch = AUDIT_ARCH_X86_64;
#elif defined(__aarch64__)
constexpr uint32_t kArch = AUDIT_ARCH_AARCH64;
#else
#error "no seccomp filter for this architecture"
#endif

[[noreturn]] void fail(const char* what) { throw std::system_error(errno, std::generic_category(), what); }

// Landlock (Linux 5.13 and later). Debian 11's headers do not have it; the
// numbers are the kernel's ABI, equal on every architecture.
constexpr long kCreateRuleset = 444, kRestrictSelf = 446;
constexpr uint32_t kAskVersion = 1;
struct LandlockRuleset {
    uint64_t access_fs, access_net, scoped;
};

}  // namespace

// Denies every file-system access, and with newer kernels TCP, UDP, Unix
// sockets and signals to other processes: handles every right that Linux 7.3
// has (ABI 11) as far as the running kernel knows it, and allows none. A right
// that a later kernel adds is not asked for; seccomp stands in front of it.
int deny_files() {
    const long version = syscall(kCreateRuleset, nullptr, 0, kAskVersion);
    if (version < 0) {
        if (errno == ENOSYS || errno == EOPNOTSUPP) return 0;  // not built in, or not switched on
        fail("landlock: version");
    }
    LandlockRuleset r = {};
    size_t size = sizeof r.access_fs;
    r.access_fs = (1ull << 13) - 1;                // ABI 1: execute to make_sym
    if (version >= 2) r.access_fs |= 1ull << 13;   // refer
    if (version >= 3) r.access_fs |= 1ull << 14;   // truncate
    if (version >= 5) r.access_fs |= 1ull << 15;   // ioctl on devices
    if (version >= 9) r.access_fs |= 1ull << 16;   // connect to a named Unix socket
    if (version >= 4) {
        r.access_net = 3;                       // bind and connect, TCP
        if (version >= 10) r.access_net |= 12;  // bind, connect and send, UDP
        size = offsetof(LandlockRuleset, scoped);
    }
    if (version >= 6) {
        r.scoped = 3;  // abstract Unix sockets, signals
        size = sizeof r;
    }
    const long ruleset = syscall(kCreateRuleset, &r, size, 0);
    if (ruleset < 0) fail("landlock: ruleset");
    if (syscall(kRestrictSelf, ruleset, 0) != 0) fail("landlock: restrict");
    close(int(ruleset));
    return int(version);
}

namespace {

// The seccomp filter, written as two lists. A system call is allowed when it
// is in the first one and its checked argument holds. The second one ends the
// process. Everything else fails with EPERM, so that a C library that tries
// something new and can do without it goes on.
enum class When {
    always,
    fd_is_stdin,        // argument 0 is 0
    fd_is_output,       // argument 0 is 1 or 2
    not_executable,     // argument 2 (protection) has no PROT_EXEC
};
struct Rule {
    long call;
    When when;
};

constexpr Rule kAllowed[] = {
    {__NR_read, When::fd_is_stdin},
    {__NR_write, When::fd_is_output},
    // Memory.
    {__NR_brk, When::always},
    {__NR_mmap, When::not_executable},
    {__NR_mprotect, When::not_executable},
    {__NR_mremap, When::always},
    {__NR_munmap, When::always},
    {__NR_madvise, When::always},
    // Locks and clocks.
    {__NR_futex, When::always},
    {__NR_clock_gettime, When::always},
    {__NR_gettimeofday, When::always},
    // The end, and coming back from a signal or a stop.
    {__NR_exit, When::always},
    {__NR_exit_group, When::always},
    {__NR_rt_sigreturn, When::always},
    {__NR_restart_syscall, When::always},
};

// What the sidecar never does once it is confined, and what code that has
// taken it over would try first: start programs and processes, reach the
// network and files, look into other processes, get more rights.
constexpr long kDeadly[] = {
    __NR_execve, __NR_execveat, __NR_clone, __NR_clone3,
    __NR_socket, __NR_connect, __NR_bind,
    __NR_openat, __NR_openat2,
    __NR_ptrace, __NR_process_vm_readv, __NR_process_vm_writev,
    __NR_bpf, __NR_io_uring_setup, __NR_mount, __NR_unshare, __NR_setns,
    __NR_kexec_load, __NR_init_module, __NR_finit_module,
#ifdef __x86_64__  // calls arm64 never had
    __NR_fork, __NR_vfork, __NR_open, __NR_creat,
#endif
};

constexpr uint32_t kAllow = SECCOMP_RET_ALLOW, kDeny = SECCOMP_RET_ERRNO | EPERM;

sock_filter load(uint32_t offset) { return BPF_STMT(BPF_LD | BPF_W | BPF_ABS, offset); }
sock_filter ret(uint32_t action) { return BPF_STMT(BPF_RET | BPF_K, action); }
// Jumps are counted in instructions from the next one.
sock_filter jump(uint16_t test, uint32_t value, uint8_t yes, uint8_t no) { return BPF_JUMP(uint16_t(BPF_JMP | test | BPF_K), value, yes, no); }

// The low half of argument n; both architectures are little-endian. Every
// checked argument is an int in the kernel, so the high half says nothing.
constexpr uint32_t arg(int n) { return uint32_t(offsetof(seccomp_data, args) + size_t(n) * 8); }

void add(std::vector<sock_filter>& p, const Rule& rule) {
    const uint32_t call = uint32_t(rule.call);
    switch (rule.when) {
        case When::always:
            p.insert(p.end(), {jump(BPF_JEQ, call, 0, 1), ret(kAllow)});
            return;
        case When::fd_is_stdin:
            p.insert(p.end(), {jump(BPF_JEQ, call, 0, 4), load(arg(0)), jump(BPF_JEQ, 0, 0, 1), ret(kAllow), ret(kDeny)});
            return;
        case When::fd_is_output:
            p.insert(p.end(), {jump(BPF_JEQ, call, 0, 5), load(arg(0)), jump(BPF_JEQ, 1, 1, 0), jump(BPF_JEQ, 2, 0, 1), ret(kAllow), ret(kDeny)});
            return;
        case When::not_executable:
            p.insert(p.end(), {jump(BPF_JEQ, call, 0, 4), load(arg(2)), jump(BPF_JSET, PROT_EXEC, 1, 0), ret(kAllow), ret(kDeny)});
            return;
    }
}

}  // namespace

void deny_calls() {
    std::vector<sock_filter> p = {
        load(offsetof(seccomp_data, arch)),
        jump(BPF_JEQ, kArch, 1, 0),
        ret(SECCOMP_RET_KILL_PROCESS),  // a 32-bit system call: never ours
        load(offsetof(seccomp_data, nr)),
    };
    for (const Rule& rule : kAllowed) add(p, rule);
    for (const long call : kDeadly) p.insert(p.end(), {jump(BPF_JEQ, uint32_t(call), 0, 1), ret(SECCOMP_RET_KILL_PROCESS)});
    p.push_back(ret(kDeny));  // x32's numbers on x86-64 end here too

    const sock_fprog program = {uint16_t(p.size()), p.data()};
    if (prctl(PR_SET_SECCOMP, SECCOMP_MODE_FILTER, &program) != 0) fail("seccomp");
}

Confinement confine() {
    if (prctl(PR_SET_DUMPABLE, 0) != 0) fail("dumpable");  // no picture in a core file
    if (prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0) fail("no_new_privs");
    // Descriptors the parent left open by mistake.
    for (int fd = 3, last = int(sysconf(_SC_OPEN_MAX)); fd < last && fd < 65536; fd++) close(fd);
    const int landlock = deny_files();
    deny_calls();
    return {true, landlock};
}
