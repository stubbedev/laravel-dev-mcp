# Watching

Every command watches the app's files with the platform's native API and
asks it for as little as it can:

- **Linux**: inotify, one watch per watched directory. Only the events that
  end a write are asked for (a file closed after writing, created, deleted or
  renamed), so a save written in many chunks wakes laraveld once. `vendor`,
  `node_modules`, `storage` and the other excluded paths hold no watch.
- **macOS**: one FSEvents stream over the app root. It holds no file
  descriptor per directory or file, and the kernel coalesces a burst of
  changes over 100ms into one wakeup. The first eight excluded directories are
  left out by the kernel itself; laraveld filters the rest.

## One watcher per app

Every command running for an app shares one watcher: `serve`, `ws`, `queue`
and `run`, each started on its own (for example by a process manager), cost
the OS one set of watches, not one each. The first command to need it starts
`laraveld __watch` in a session of its own; the others subscribe to it over a
unix socket in the app's control socket directory. It exits 2s after its last
subscriber has gone, and the next command to start starts it again. Commands
with a different watch set, such as `run --watch app`, get a watcher of their
own. Its errors are in `watcher.<key>.log` in the app's state directory.

## Limits

On Linux, a very large app, or many apps at once, can run out of inotify
watches, and the command fails with an error that names the limit:

```text
watch: add watch on <dir>: out of inotify watches: raise fs.inotify.max_user_watches (sudo sysctl fs.inotify.max_user_watches=524288): no space left on device
watch: start watching <root>: out of file descriptors: raise the open file limit (ulimit -n), and on Linux fs.inotify.max_user_instances: too many open files
watch: read events for <root>: event queue overflowed: raise fs.inotify.max_queued_events: inotify event queue overflowed
```

Raise the limit for the session with
`sudo sysctl fs.inotify.max_user_watches=524288`, and permanently with
`fs.inotify.max_user_watches=524288` in `/etc/sysctl.d/90-inotify.conf`, or
narrow `watch.include` in `laraveld.yaml`.

FSEvents on macOS has no such limit: its cost does not grow with the tree.
