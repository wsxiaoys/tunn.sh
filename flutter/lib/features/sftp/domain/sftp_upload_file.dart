import 'dart:io';
import 'dart:typed_data';

class SftpUploadFile {
  SftpUploadFile({
    required this.source,
    required this.name,
    required this.size,
  });

  SftpUploadFile.local({
    required String localPath,
    required String name,
    required int size,
  }) : this(source: () => File(localPath).openRead(), name: name, size: size);

  final String name;
  final int size;
  final Stream<List<int>> Function() source;

  Stream<Uint8List> openRead() {
    return source().map(
      (chunk) => chunk is Uint8List ? chunk : Uint8List.fromList(chunk),
    );
  }
}
