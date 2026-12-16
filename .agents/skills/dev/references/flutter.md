# Flutter Checklist

Check these whenever implementing or reviewing changes under `flutter/`:

- **Connection & channel reuse**: if a change touches or opens a connection/channel (SSH, SFTP, proxy, watch stream), check whether an existing session or pool can be reused instead of dialing a parallel one, and check sibling entry points for the same capability.
