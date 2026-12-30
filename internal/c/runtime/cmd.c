
// ---- commands
//
// A cmd starts its procs one after the other, the ones that feed another one first. The last
// one is the command of the statement. Everything that a proc shouldn't get is closed on exec.

typedef enum {
  LSH_INHERIT, // the script's own stream
  LSH_COLLECT,
  LSH_PIPE,
  LSH_FILE,
  LSH_APPEND,
  LSH_DISCARD,
  LSH_STDOUT, // only for stderr, where stdout goes
  LSH_TEXT,   // only for stdin, like the next one
  LSH_SOURCE,
} lsh_kind;

typedef struct {
  lsh_kind kind;
  lsh_str *text; // the path, or the input of LSH_TEXT
  int fd;        // the temp file
} lsh_stream;

typedef struct lsh_proc {
  volatile pid_t pid; // 0 when it isn't running
  int64_t code;
  bool stopped;
  lsh_arr *args; // starts with the name
  lsh_arr *env;  // names and values in turns
  lsh_str *dir;  // NULL for the script's
  lsh_stream in, out, err;
  int pipe;                // where its pipe is read, -1 without one
  struct lsh_proc *reader; // the proc that reads the pipe, NULL when the script does
  bool byPath;             // the reader gets it as an argument
} lsh_proc;

typedef struct lsh_cmd {
  struct lsh_cmd *outer; // the one that was running already
  lsh_proc *procs;       // NULL when it isn't running
  int count;
  // what the script has read of the pipe, the next line starts at at
  lsh_buf read;
  int64_t at, scanned;
  bool ended; // there is no more to read
  bool done;  // the script knows it
} lsh_cmd;

static lsh_cmd *volatile lsh_running;
// the script waits for a command that it doesn't read
static volatile sig_atomic_t lsh_waiting;
static volatile sig_atomic_t lsh_interrupted;

static const int lsh_signals[] = {SIGINT, SIGQUIT, SIGTERM, SIGHUP, SIGPIPE};
#define LSH_SIGNALS (sizeof lsh_signals / sizeof *lsh_signals)

static void lsh_procStop(lsh_proc *p) {
  // kill(0) would reach the script and its caller
  if (p->pid > 0) kill(p->pid, SIGTERM);
}

static void lsh_killAll(void) {
  for (lsh_cmd *c = lsh_running; c; c = c->outer) {
    for (int i = 0; i < c->count; i++) lsh_procStop(&c->procs[i]);
  }
}

static void lsh_dieOf(int sig) {
  lsh_killAll();
  signal(sig, SIG_DFL);
  raise(sig);
}

static void lsh_onSignal(int sig) {
  // The terminal sends Ctrl-C to the command too, and a program like ssh handles it. Like in
  // bash, the script only ends when the command died of it.
  if (lsh_waiting && (sig == SIGINT || sig == SIGQUIT)) {
    lsh_interrupted = sig;
    return;
  }
  lsh_dieOf(sig);
}

static void lsh_cmdInit(void) {
  static bool ready;
  if (ready) return;
  ready = true;
  atexit(lsh_killAll);

  struct sigaction old, handler = {.sa_handler = lsh_onSignal, .sa_flags = SA_RESTART};
  for (size_t i = 0; i < LSH_SIGNALS; i++) {
    // one that the caller ignores, like nohup, stays ignored
    if (sigaction(lsh_signals[i], NULL, &old) == 0 && old.sa_handler == SIG_DFL) {
      sigaction(lsh_signals[i], &handler, NULL);
    }
  }
  // with an ignored SIGCHLD, wait doesn't get the exit codes
  signal(SIGCHLD, SIG_DFL);
}

static void lsh_cantStart(const char *what) {
  fprintf(stderr, "%s: %s\n", what, strerror(errno));
  exit(2);
}

// ownFd keeps fd from the procs. When the script got no stdin, stdout or stderr, a new fd can
// have its number, it moves away from there.
static int lsh_ownFd(int fd) {
  if (fd >= 0 && fd < 3) {
    int low = fd;
    fd = fcntl(low, F_DUPFD, 3);
    close(low);
  }
  if (fd < 0) lsh_cantStart("can't open a pipe or temp file for a command");
  fcntl(fd, F_SETFD, FD_CLOEXEC);
  return fd;
}

// tempFile has no name anymore, so nobody has to remove it
static int lsh_tempFile(void) {
  const char *dir = getenv("TMPDIR");
  lsh_buf path = {0};
  dir = dir && *dir ? dir : "/tmp";
  lsh_put(&path, dir, (int64_t)strlen(dir));
  lsh_put(&path, "/lush.XXXXXX", 13);
  int fd = mkstemp(path.b);
  if (fd >= 0) unlink(path.b);
  fd = lsh_ownFd(fd);
  free(path.b);
  return fd;
}

static void lsh_cmdNew(lsh_cmd *c, int count) {
  lsh_cmdInit();
  *c = (lsh_cmd){.outer = lsh_running};
  c->procs = lsh_alloc(NULL, count * (int64_t)sizeof(lsh_proc));
  memset(c->procs, 0, (size_t)count * sizeof(lsh_proc));
  lsh_running = c;
}

// cmdProc adds the next proc, its fields are set before cmdStart
static lsh_proc *lsh_cmdProc(lsh_cmd *c) {
  lsh_proc *p = &c->procs[c->count];
  *p = (lsh_proc){.args = &lsh_noStrs, .env = &lsh_noStrs, .pipe = -1, .in.fd = -1, .out.fd = -1, .err.fd = -1};
  c->count++;
  return p;
}

static void lsh_procEnv(lsh_proc *p, const char *name, lsh_str *value) {
  lsh_arrAdd(&p->env, (lsh_val){.s = lsh_text(name)});
  lsh_arrAdd(&p->env, (lsh_val){.s = value});
}

static void lsh_procStdin(lsh_proc *p, lsh_proc *source) {
  p->in.kind = LSH_SOURCE;
  source->reader = p;
}

static void lsh_procPath(lsh_proc *p, lsh_proc *source) {
  char path[32];
  snprintf(path, sizeof path, "/dev/fd/%d", source->pipe);
  lsh_arrAdd(&p->args, (lsh_val){.s = lsh_text(path)});
  source->reader = p;
  source->byPath = true;
}

static void lsh_redirect(lsh_stream *s, int fd) {
  int from = s->fd;
  if (s->kind == LSH_FILE || s->kind == LSH_APPEND || s->kind == LSH_DISCARD) {
    const char *path = s->kind == LSH_DISCARD ? "/dev/null" : s->text->b;
    int mode = fd == 0 ? O_RDONLY : s->kind == LSH_APPEND ? O_WRONLY | O_CREAT | O_APPEND : O_WRONLY | O_CREAT | O_TRUNC;
    from = open(path, mode, 0666);
    if (from < 0) {
      fprintf(stderr, "%s: %s\n", path, strerror(errno));
      _exit(1);
    }
  }
  if (from >= 0 && from != fd) {
    dup2(from, fd);
    if (from != s->fd) close(from);
  }
}

// procRun turns the forked process into the command
static void lsh_procRun(lsh_cmd *c, lsh_proc *p, int pipe) {
  // stderr comes before stdout, so the error of a file that can't be opened goes where stderr
  // goes. The paths of the files are relative to the script's working directory.
  if (p->err.kind == LSH_PIPE) dup2(pipe, 2);
  lsh_redirect(&p->err, 2);
  if (p->out.kind == LSH_PIPE) dup2(pipe, 1);
  lsh_redirect(&p->out, 1);
  if (p->err.kind == LSH_STDOUT) dup2(1, 2);
  lsh_redirect(&p->in, 0);

  for (int i = 0; i < c->count; i++) {
    lsh_proc *source = &c->procs[i];
    if (source->reader != p) continue;
    if (source->byPath) {
      fcntl(source->pipe, F_SETFD, 0);
    } else {
      dup2(source->pipe, 0);
    }
  }

  if (p->dir && p->dir->len > 0) {
    if (chdir(p->dir->b) != 0) {
      fprintf(stderr, "cd: %s: %s\n", p->dir->b, strerror(errno));
      _exit(1);
    }
    // like cd, some programs trust it
    char dir[4096];
    if (getcwd(dir, sizeof dir)) setenv("PWD", dir, 1);
  }
  for (int64_t i = 0; i < p->env->len; i += 2) setenv(p->env->v[i].s->b, p->env->v[i + 1].s->b, 1);

  char **argv = lsh_alloc(NULL, (p->args->len + 1) * (int64_t)sizeof(char *));
  for (int64_t i = 0; i < p->args->len; i++) argv[i] = p->args->v[i].s->b;
  argv[p->args->len] = NULL;
  execvp(argv[0], argv);

  bool missing = errno == ENOENT;
  fprintf(stderr, "%s: %s\n", argv[0], missing && !strchr(argv[0], '/') ? "command not found" : strerror(errno));
  _exit(missing ? 127 : 126);
}

static void lsh_cmdStart(lsh_cmd *c, lsh_proc *p) {
  if (p->in.kind == LSH_TEXT) {
    p->in.fd = lsh_tempFile();
    if (!lsh_write(p->in.fd, p->in.text->b, p->in.text->len)) lsh_cantStart("can't write the stdin of a command");
    lseek(p->in.fd, 0, SEEK_SET);
  }
  if (p->out.kind == LSH_COLLECT) p->out.fd = lsh_tempFile();
  if (p->err.kind == LSH_COLLECT) p->err.fd = lsh_tempFile();

  int fds[2] = {-1, -1};
  if (p->out.kind == LSH_PIPE || p->err.kind == LSH_PIPE) {
    if (pipe(fds) != 0) lsh_cantStart("can't open a pipe for a command");
    p->pipe = lsh_ownFd(fds[0]);
    fds[1] = lsh_ownFd(fds[1]);
  }

  // The script's handler would stop the other procs, so a signal that comes right after the
  // fork waits until the new process has the default action again.
  sigset_t handled, old;
  sigemptyset(&handled);
  for (size_t i = 0; i < LSH_SIGNALS; i++) sigaddset(&handled, lsh_signals[i]);
  sigprocmask(SIG_BLOCK, &handled, &old);

  pid_t pid = fork();
  if (pid < 0) lsh_cantStart("can't start a command");
  if (pid == 0) {
    struct sigaction current;
    for (size_t i = 0; i < LSH_SIGNALS; i++) {
      sigaction(lsh_signals[i], NULL, &current);
      if (current.sa_handler == lsh_onSignal) signal(lsh_signals[i], SIG_DFL);
    }
    sigprocmask(SIG_SETMASK, &old, NULL);
    lsh_procRun(c, p, fds[1]);
  }
  p->pid = pid;
  sigprocmask(SIG_SETMASK, &old, NULL);

  // the last reader or writer of a pipe that closes it ends the other side
  if (fds[1] >= 0) close(fds[1]);
  for (int i = 0; i < c->count; i++) {
    if (c->procs[i].reader != p) continue;
    close(c->procs[i].pipe);
    c->procs[i].pipe = -1;
  }
}

static void lsh_procWait(lsh_proc *p) {
  int status = 0;
  while (waitpid(p->pid, &status, 0) < 0 && errno == EINTR) {}
  p->pid = 0;
  p->code = WIFSIGNALED(status) ? 128 + WTERMSIG(status) : WEXITSTATUS(status);
}

static void lsh_closePipe(lsh_proc *p) {
  if (p->pipe >= 0) close(p->pipe);
  p->pipe = -1;
}

// cmdLine reads the next line of the pipe, it's false at the end
static bool lsh_cmdLine(lsh_cmd *c, lsh_str **line) {
  int fd = c->procs[c->count - 1].pipe;
  for (;;) {
    char *end = c->read.len > c->scanned ? memchr(c->read.b + c->scanned, '\n', (size_t)(c->read.len - c->scanned)) : NULL;
    c->scanned = end ? end - c->read.b : c->read.len;
    if (end || (c->ended && c->at < c->read.len)) {
      lsh_strSet(line, lsh_clean(c->read.b + c->at, c->scanned - c->at));
      c->scanned += end ? 1 : 0;
      c->at = c->scanned;
      return true;
    }
    if (c->ended) {
      c->done = true;
      return false;
    }

    if (c->at > 0) memmove(c->read.b, c->read.b + c->at, (size_t)(c->read.len - c->at));
    c->read.len -= c->at;
    c->scanned -= c->at;
    c->at = 0;
    char part[65536];
    ssize_t n = read(fd, part, sizeof part);
    if (n > 0) lsh_put(&c->read, part, n);
    if (n == 0 || (n < 0 && errno != EINTR)) c->ended = true;
  }
}

// cmdWait waits for the procs. The last one is stopped when the script didn't read its pipe to
// the end, and the ones that feed another one when that has ended, nobody reads them anymore.
static void lsh_cmdWait(lsh_cmd *c) {
  lsh_proc *last = &c->procs[c->count - 1];
  if (last->pipe >= 0) {
    // the signal comes first, or it could die of the closed pipe
    last->stopped = !c->done;
    if (last->stopped) lsh_procStop(last);
    lsh_closePipe(last);
    lsh_procWait(last);
  } else {
    lsh_waiting = 1;
    lsh_procWait(last);
    lsh_waiting = 0;
    if (lsh_interrupted && last->code == 128 + lsh_interrupted) lsh_dieOf(lsh_interrupted);
    lsh_interrupted = 0;
  }

  for (lsh_proc *p = c->procs; p < last; p++) lsh_procStop(p);
  for (lsh_proc *p = c->procs; p < last; p++) {
    lsh_procWait(p);
    p->stopped = p->code == 128 + SIGPIPE || p->code == 128 + SIGTERM;
  }
}

// collected reads the temp file of a stream. A process in the background can still write to it
// and has the same position, so that one doesn't change.
static void lsh_collected(lsh_stream *s, lsh_buf *b) {
  char part[65536];
  ssize_t n;
  while ((n = pread(s->fd, part, sizeof part, b->len)) > 0 || (n < 0 && errno == EINTR)) {
    if (n > 0) lsh_put(b, part, n);
  }
}

static lsh_str *lsh_cmdText(lsh_stream *s) {
  lsh_buf b = {0};
  lsh_collected(s, &b);
  if (b.len > 0 && b.b[b.len - 1] == '\n') b.len--;
  return lsh_bufStr(&b);
}

static lsh_arr *lsh_cmdLines(lsh_stream *s) {
  lsh_buf b = {0};
  lsh_collected(s, &b);
  lsh_str *text = lsh_bufStr(&b);
  lsh_arr *lines = lsh_lines(text);
  lsh_strDrop(text);
  return lines;
}

static void lsh_streamFree(lsh_stream *s) {
  if (s->fd >= 0) close(s->fd);
  if (s->text) lsh_strDrop(s->text);
}

static void lsh_cmdFree(lsh_cmd *c) {
  lsh_running = c->outer;
  for (lsh_proc *p = c->procs; p < c->procs + c->count; p++) {
    lsh_arrDrop(p->args);
    lsh_arrDrop(p->env);
    if (p->dir) lsh_strDrop(p->dir);
    lsh_streamFree(&p->in);
    lsh_streamFree(&p->out);
    lsh_streamFree(&p->err);
  }
  free(c->read.b);
  free(c->procs);
  *c = (lsh_cmd){0};
}

// cmdStop ends a cmd whose body is left early, it does nothing when the cmd isn't running
static void lsh_cmdStop(lsh_cmd *c) {
  if (!c->procs) return;
  lsh_proc *end = c->procs + c->count;
  for (lsh_proc *p = c->procs; p < end; p++) lsh_procStop(p);
  for (lsh_proc *p = c->procs; p < end; p++) lsh_closePipe(p);
  for (lsh_proc *p = c->procs; p < end; p++) lsh_procWait(p);
  lsh_cmdFree(c);
}
