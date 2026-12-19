//go:build ignore

#include "common.h"

/*
 * readtracer reports what is read of chosen overlay filesystems, each mounted
 * for one observation and not read before it, so that its dentry cache starts
 * empty: the first lookup of every name, found or not, calls ovl_lookup, with
 * the path already resolved by the VFS, and every listing calls iterate_dir.
 *
 * userspace names an overlay by its superblock's device number. Anything that
 * keeps an event from reaching it marks the observation lost.
 *
 * The programs are kprobes, not fentry. A kprobe program runs to its end with
 * preemption disabled, and the kernel skips, and counts, a program of a trace
 * event that would start on a CPU running another, so no two programs use the
 * per-CPU scratch event below at once. An fentry program runs with preemption
 * on: a task preempted inside one makes the kernel skip that program for every
 * other task on the CPU, which left many observations incomplete under load,
 * and a preempted program's scratch event can be overwritten by another.
 */

char LICENSE[] SEC("license") = "GPL";

#define MAX_DEPTH 128
/* PATH_BYTES is a power of two, so that an offset is bounded by masking. */
#define PATH_BYTES 4096
#define NAME_BYTES 256
#define S_IFMT 00170000
#define S_IFDIR 0040000

#define KIND_LOOKUP 0
#define KIND_LIST 1

struct observation {
    __u64 id;
    __u32 lost;
    __u32 pad;
};

/* the overlays observed, by superblock device number */
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 8192);
    __type(key, __u32);
    __type(value, struct observation);
} observations SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, 1 << 24);
} events SEC(".maps");

struct event {
    __u64 id;
    __u32 kind;
    __u32 len;
    /* the names along the path, the last first, each NUL terminated */
    char names[PATH_BYTES + NAME_BYTES];
};

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, struct event);
} scratch SEC(".maps");

static __always_inline struct observation *observed(struct dentry *dentry)
{
    __u32 dev = BPF_CORE_READ(dentry, d_sb, s_dev);

    return bpf_map_lookup_elem(&observations, &dev);
}

static __always_inline void report(struct observation *obs, struct dentry *dentry, __u32 kind)
{
    __u32 zero = 0;
    __u32 off = 0;
    int depth;
    struct event *e = bpf_map_lookup_elem(&scratch, &zero);

    if (!e)
        goto lost;
    e->id = obs->id;
    e->kind = kind;
    for (depth = 0; depth < MAX_DEPTH; depth++) {
        struct dentry *parent = BPF_CORE_READ(dentry, d_parent);
        long n;

        if (parent == dentry)
            break;
        n = bpf_probe_read_kernel_str(&e->names[off & (PATH_BYTES - 1)], NAME_BYTES,
                                      BPF_CORE_READ(dentry, d_name.name));
        if (n <= 0)
            goto lost;
        off += n;
        if (off >= PATH_BYTES)
            goto lost;
        dentry = parent;
    }
    if (depth == MAX_DEPTH)
        goto lost;
    e->len = off & (PATH_BYTES - 1);
    if (bpf_ringbuf_output(&events, e, __builtin_offsetof(struct event, names) + (off & (PATH_BYTES - 1)), 0))
        goto lost;
    return;
lost:
    obs->lost = 1;
}

static __always_inline void lookup(struct dentry *dentry)
{
    struct observation *obs = observed(dentry);

    if (obs)
        report(obs, dentry, KIND_LOOKUP);
}

static __always_inline void list(struct file *file)
{
    struct dentry *dentry = BPF_CORE_READ(file, f_path.dentry);
    struct observation *obs = observed(dentry);

    if (obs)
        report(obs, dentry, KIND_LIST);
}

/* A renamed directory takes the content below it to paths that the lower
 * filesystem doesn't have it at. */
static __always_inline void renamed(struct dentry *dentry)
{
    struct observation *obs = observed(dentry);

    if (obs && (BPF_CORE_READ(dentry, d_inode, i_mode) & S_IFMT) == S_IFDIR)
        obs->lost = 1;
}

SEC("kprobe/ovl_lookup")
int BPF_KPROBE(kprobe_ovl_lookup, struct inode *dir, struct dentry *dentry)
{
    lookup(dentry);
    return 0;
}

SEC("kprobe/iterate_dir")
int BPF_KPROBE(kprobe_iterate_dir, struct file *file)
{
    list(file);
    return 0;
}

SEC("kprobe/security_inode_rename")
int BPF_KPROBE(kprobe_rename, struct inode *old_dir, struct dentry *old_dentry,
               struct inode *new_dir, struct dentry *new_dentry)
{
    renamed(old_dentry);
    renamed(new_dentry);
    return 0;
}
