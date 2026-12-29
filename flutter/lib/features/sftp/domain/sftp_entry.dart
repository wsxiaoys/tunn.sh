enum SftpEntryKind { directory, file, symlink, other }

class SftpEntry {
  const SftpEntry({
    required this.name,
    required this.path,
    required this.kind,
    this.size,
    this.modifiedAt,
    this.permissions,
  });

  final String name;
  final String path;
  final SftpEntryKind kind;
  final int? size;
  final DateTime? modifiedAt;

  final int? permissions;

  bool get isDirectory => kind == SftpEntryKind.directory;
  bool get isSymlink => kind == SftpEntryKind.symlink;

  bool get isNavigable => isDirectory || isSymlink;
}
