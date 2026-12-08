import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';

import '../../support/test_doubles.dart';

void main() {
  group('SftpEntry', () {
    SftpEntry withMode(String octal) => SftpEntry(
      name: 'f',
      path: '/f',
      kind: SftpEntryKind.file,
      permissions: int.parse(octal, radix: 8),
    );

    test('formats permission bits like ls', () {
      expect(withMode('755').permissionString, 'rwxr-xr-x');
      expect(withMode('644').permissionString, 'rw-r--r--');
      expect(withMode('000').permissionString, '---------');
    });

    test('directories and symlinks are navigable; files are not', () {
      expect(entry(SftpEntryKind.directory).isNavigable, isTrue);
      expect(entry(SftpEntryKind.symlink).isNavigable, isTrue);
      expect(entry(SftpEntryKind.file).isNavigable, isFalse);
    });
  });
}
