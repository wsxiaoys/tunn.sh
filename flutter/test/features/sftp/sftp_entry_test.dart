import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';

import '../../support/sftp_doubles.dart';

void main() {
  group('SftpEntry', () {
    test('directories and symlinks are navigable; files are not', () {
      expect(entry(SftpEntryKind.directory).isNavigable, isTrue);
      expect(entry(SftpEntryKind.symlink).isNavigable, isTrue);
      expect(entry(SftpEntryKind.file).isNavigable, isFalse);
    });
  });
}
