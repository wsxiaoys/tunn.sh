import 'dart:typed_data';

import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';

/// Thrown by [SftpSession.readToFile] when an in-flight download is cancelled
/// by the caller.
class SftpDownloadCancelledException implements Exception {
  const SftpDownloadCancelledException();

  @override
  String toString() => 'Download cancelled';
}

/// Thrown by [SftpSession.read] or [SftpSession.readToFile] when the remote
/// file exceeds `maxBytes`.
class SftpFileTooLargeException implements Exception {
  const SftpFileTooLargeException({
    required this.bytesRead,
    required this.maxBytes,
  });

  final int bytesRead;
  final int maxBytes;

  @override
  String toString() => 'File exceeds maximum preview size ($maxBytes bytes)';
}

abstract class SftpSession {
  Future<List<SftpEntry>> list(String path);

  /// Inspects [path] (following symlinks) and returns its entry metadata, or
  /// null when the path does not exist or cannot be stat'd.
  Future<SftpEntry?> stat(String path);

  Future<String> resolve(String path);

  /// Reads the remote file at [path] into memory.
  ///
  /// Throws [SftpFileTooLargeException] when [maxBytes] is set and the remote
  /// file exceeds it.
  Future<Uint8List> read(
    String path, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
  });

  /// Streams the remote file at [path] directly into [localPath], returning the
  /// total number of bytes written.
  ///
  /// Throws [SftpDownloadCancelledException] when [cancel] completes before the
  /// download finishes and [SftpFileTooLargeException] if [maxBytes] is
  /// exceeded, cleaning up any partial file at [localPath].
  Future<int> readToFile(
    String path,
    String localPath, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
    Future<void>? cancel,
  });

  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  });

  Future<void> makeDirectory(String path);

  Future<void> rename(String from, String to);

  Future<void> delete(SftpEntry entry);

  Future<void> close();
}

/// Optional fast-path implemented by SFTP sessions that can upload directly
/// from an on-disk file path without buffering chunks through Dart.
abstract interface class LocalFileUploadSftpSession implements SftpSession {
  Future<void> writeFile(
    String path,
    String localPath,
    int length, {
    void Function(int bytesSent)? onProgress,
  });
}
