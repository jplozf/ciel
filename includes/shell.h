/*
 * shell.h - small shell-like commands for CIEL (POSIX systems).
 *
 *   :include "/home/you/.ciel/shell.h"
 *
 * Inside CIEL, commands that change files do nothing while earlier statements
 * are replayed, so that rm(), mv(), cp()... run only once.
 */
#ifndef CIEL_SHELL_H
#define CIEL_SHELL_H

#ifndef _DEFAULT_SOURCE
#define _DEFAULT_SOURCE 1
#endif

#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <time.h>
#include <unistd.h>
#include <utime.h>

#ifdef CIEL_REPL
#define SH_REPLAYING ciel_replaying
#else
#define SH_REPLAYING 0
#endif

#define SH_PATH 4096

static inline void sh_error(const char *cmd, const char *path) {
    fprintf(stderr, "%s: %s: %s\n", cmd, path, strerror(errno));
}

/* pwd() prints the current directory. */
static inline void pwd(void) {
    char buf[SH_PATH];
    if (getcwd(buf, sizeof buf)) puts(buf);
    else sh_error("pwd", ".");
}

/* cd("dir") changes directory; cd(NULL) goes home. */
static inline void cd(const char *path) {
    if (SH_REPLAYING) return; /* CIEL already remembers the directory */
    if (!path || !*path) path = getenv("HOME");
    if (!path || chdir(path) != 0) {
        sh_error("cd", path ? path : "HOME");
        return;
    }
    /* Tell CIEL where we are now. */
    const char *file = getenv("CIEL_CWD_FILE");
    char buf[SH_PATH];
    if (file && getcwd(buf, sizeof buf)) {
        FILE *f = fopen(file, "w");
        if (f) {
            fputs(buf, f);
            fclose(f);
        }
    }
}

static inline int sh_cmp(const void *a, const void *b) {
    return strcmp(*(char *const *)a, *(char *const *)b);
}

static inline void sh_list(const char *path, int details) {
    if (!path || !*path) path = ".";
    DIR *d = opendir(path);
    if (!d) { sh_error("ls", path); return; }

    char **names = NULL;
    size_t n = 0, cap = 0;
    struct dirent *e;
    while ((e = readdir(d)) != NULL) {
        if (e->d_name[0] == '.') continue; /* hidden files */
        if (n == cap) {
            cap = cap ? cap * 2 : 64;
            char **tmp = realloc(names, cap * sizeof *names);
            if (!tmp) break;
            names = tmp;
        }
        size_t len = strlen(e->d_name) + 1;
        if (!(names[n] = malloc(len))) break;
        memcpy(names[n++], e->d_name, len);
    }
    closedir(d);
    if (n) qsort(names, n, sizeof *names, sh_cmp);

    for (size_t i = 0; i < n; i++) {
        char full[SH_PATH];
        struct stat st;
        snprintf(full, sizeof full, "%s/%s", path, names[i]);
        if (lstat(full, &st) != 0) {
            sh_error("ls", full);
        } else {
            const char *mark = S_ISDIR(st.st_mode) ? "/" : S_ISLNK(st.st_mode) ? "@" : "";
            if (details) {
                char date[32] = "?";
                struct tm *tm = localtime(&st.st_mtime);
                if (tm) strftime(date, sizeof date, "%Y-%m-%d %H:%M", tm);
                printf("%04o %10lld  %s  %s%s\n", (unsigned)(st.st_mode & 07777),
                       (long long)st.st_size, date, names[i], mark);
            } else {
                printf("%s%s\n", names[i], mark);
            }
        }
        free(names[i]);
    }
    free(names);
}

/* ls(".") lists names; ll(".") adds permissions, size and date. */
static inline void ls(const char *path) { sh_list(path, 0); }
static inline void ll(const char *path) { sh_list(path, 1); }

/* cat("file") prints a file. */
static inline void cat(const char *path) {
    FILE *f = fopen(path, "rb");
    if (!f) { sh_error("cat", path); return; }
    char buf[4096];
    size_t n;
    while ((n = fread(buf, 1, sizeof buf, f)) > 0) fwrite(buf, 1, n, stdout);
    if (ferror(f)) sh_error("cat", path);
    fclose(f);
}

/* head("file", 10) prints the first lines. */
static inline void head(const char *path, int lines) {
    FILE *f = fopen(path, "r");
    if (!f) { sh_error("head", path); return; }
    int c;
    while (lines > 0 && (c = fgetc(f)) != EOF) {
        putchar(c);
        if (c == '\n') lines--;
    }
    fclose(f);
}

/* wc("file") prints lines, words and bytes. */
static inline void wc(const char *path) {
    FILE *f = fopen(path, "rb");
    if (!f) { sh_error("wc", path); return; }
    long long lines = 0, words = 0, bytes = 0;
    int c, in_word = 0;
    while ((c = fgetc(f)) != EOF) {
        bytes++;
        if (c == '\n') lines++;
        if (c == ' ' || (c >= '\t' && c <= '\r')) in_word = 0;
        else if (!in_word) { in_word = 1; words++; }
    }
    fclose(f);
    printf("%lld %lld %lld %s\n", lines, words, bytes, path);
}

/* grep("text", "file") prints matching lines (plain text, no regex). */
static inline void grep(const char *text, const char *path) {
    FILE *f = fopen(path, "r");
    if (!f) { sh_error("grep", path); return; }
    char line[SH_PATH]; /* longer lines are searched in pieces */
    int number = 0;
    while (fgets(line, sizeof line, f)) {
        number++;
        if (strstr(line, text))
            printf("%d:%s%s", number, line, strchr(line, '\n') ? "" : "\n");
    }
    fclose(f);
}

/* If dst is a directory, the target is dst/<name of src>. */
static inline int sh_target(char *out, size_t size, const char *src, const char *dst) {
    struct stat st;
    int n;
    if (stat(dst, &st) == 0 && S_ISDIR(st.st_mode)) {
        const char *slash = strrchr(src, '/');
        n = snprintf(out, size, "%s/%s", dst, slash ? slash + 1 : src);
    } else {
        n = snprintf(out, size, "%s", dst);
    }
    if (n >= 0 && (size_t)n < size) return 0;
    errno = ENAMETOOLONG;
    return -1;
}

static inline int sh_copy(const char *cmd, const char *src, const char *dst) {
    struct stat a, b;
    if (stat(src, &a) != 0) { sh_error(cmd, src); return -1; }
    if (!S_ISREG(a.st_mode)) {
        fprintf(stderr, "%s: %s: not a regular file\n", cmd, src);
        return -1;
    }
    /* Opening dst for writing would empty src if both are the same file. */
    if (stat(dst, &b) == 0 && a.st_dev == b.st_dev && a.st_ino == b.st_ino) {
        fprintf(stderr, "%s: '%s' and '%s' are the same file\n", cmd, src, dst);
        return -1;
    }
    FILE *in = fopen(src, "rb");
    if (!in) { sh_error(cmd, src); return -1; }
    FILE *out = fopen(dst, "wb");
    if (!out) { sh_error(cmd, dst); fclose(in); return -1; }

    char buf[4096];
    size_t n;
    int status = 0;
    while ((n = fread(buf, 1, sizeof buf, in)) > 0)
        if (fwrite(buf, 1, n, out) != n) { status = -1; break; }
    if (ferror(in)) status = -1;
    fclose(in);
    if (fclose(out) != 0) status = -1;
    if (status != 0) sh_error(cmd, dst);
    else chmod(dst, a.st_mode & 0777);
    return status;
}

/* cp("src", "dst") copies a file, overwriting dst. */
static inline void cp(const char *src, const char *dst) {
    char target[SH_PATH];
    if (SH_REPLAYING) return;
    if (sh_target(target, sizeof target, src, dst) != 0) sh_error("cp", dst);
    else sh_copy("cp", src, target);
}

/* mv("src", "dst") renames or moves, overwriting dst. */
static inline void mv(const char *src, const char *dst) {
    char target[SH_PATH];
    if (SH_REPLAYING) return;
    if (sh_target(target, sizeof target, src, dst) != 0) { sh_error("mv", dst); return; }
    if (rename(src, target) == 0) return;
    if (errno != EXDEV) { sh_error("mv", src); return; }
    /* Other filesystem: copy, then delete the original. */
    if (sh_copy("mv", src, target) == 0 && unlink(src) != 0) sh_error("mv", src);
}

/* rm("file") deletes a file. There is no recursive delete, on purpose. */
static inline void rm(const char *path) {
    if (!SH_REPLAYING && unlink(path) != 0) sh_error("rm", path);
}

/* makedir("dir") and removedir("dir") (empty directories only). */
static inline void makedir(const char *path) {
    if (!SH_REPLAYING && mkdir(path, 0777) != 0) sh_error("makedir", path);
}

static inline void removedir(const char *path) {
    if (!SH_REPLAYING && rmdir(path) != 0) sh_error("removedir", path);
}

/* touch("file") creates a file or updates its date. */
static inline void touch(const char *path) {
    if (SH_REPLAYING) return;
    int fd = open(path, O_WRONLY | O_CREAT, 0666);
    if (fd >= 0) close(fd);
    if (utime(path, NULL) != 0) sh_error("touch", path);
}

#endif /* CIEL_SHELL_H */