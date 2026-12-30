import 'dart:io';
import 'dart:typed_data';

class SftpUploadFile {
  SftpUploadFile({
    required this.source,
    required this.name,
    required this.size,
    this.localPath,
  });

  SftpUploadFile.local({
    required String localPath,
    required String name,
    required int size,
  }) : this(
         source: () => File(localPath).openRead(),
         name: name,
         size: size,
         localPath: localPath,
       );

  final String name;
  final int size;
  final Stream<List<int>> Function() source;

  /// On-disk path when backed by a local file (enables zero-copy Go
  /// `upload_from_file`); null for in-memory streams.
  final String? localPath;

  Stream<Uint8List> openRead() {
    return source().map(
      (chunk) => chunk is Uint8List ? chunk : Uint8List.fromList(chunk),
    );
  }
}
