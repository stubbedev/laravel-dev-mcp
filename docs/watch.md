# Watch limits

Every command watches the app's files natively (inotify on Linux, kqueue on
macOS); `vendor`, `node_modules`, `storage` and the other excluded paths cost
nothing. In a very large app the OS limit can run out, and the command fails
with an error that names the limit:

```text
watch: add watch on <dir>: out of inotify watches: raise fs.inotify.max_user_watches (sudo sysctl fs.inotify.max_user_watches=524288): no space left on device
watch: add watch on <dir>: out of file descriptors: raise the open file limit (ulimit -n), and on Linux fs.inotify.max_user_instances: too many open files
watch: read events for <root>: event queue overflowed: raise fs.inotify.max_queued_events: fsnotify: queue or buffer overflow
```

- **Linux**: inotify needs one watch per directory. Raise the limit for the
  session with `sudo sysctl fs.inotify.max_user_watches=524288`, and
  permanently with `fs.inotify.max_user_watches=524288` in
  `/etc/sysctl.d/90-inotify.conf`.
- **macOS**: kqueue needs one open file per watched directory and per watched
  file. laraveld watches every directory, and watches files one by one while
  the total stays within half the soft open-file limit (the Go runtime raises
  the soft limit to the hard limit at start, 10240 on a stock Mac), which
  leaves the other half for the server and its children. Files beyond that
  budget are watched through their directory: creating, deleting, renaming or
  atomically saving them is still noticed at once, but an in-place edit is
  noticed by rescanning the directory every second. laraveld says so once:

  ```text
  watch: over the budget of 5120 descriptors (half the open-file limit of 10240); changes to the files beyond it are noticed by rescanning their directories every 1s (raise ulimit -n to watch every file instantly)
  ```

  Measured on GitHub's macOS 26 runner (limit 10240) with a synthetic app of
  8,452 watched files in 431 directories: watching every file took 8,887
  descriptors; now it takes 5,120 (the budget), in-place edits beyond the
  budget show up within about 0.85s, and the rescans cost about 5% of one
  core while idle. With a soft limit of 800 it takes 431, one per directory.
  Rerun the measurement with
  `LARAVELD_MEASURE_WATCH=1 go test ./internal/watch/ -run TestMeasureDescriptors -v`.
  To watch every file instantly, raise the limit (`ulimit -n`, or
  `launchctl limit maxfiles`) or narrow `watch.include` in `laraveld.yaml`.
