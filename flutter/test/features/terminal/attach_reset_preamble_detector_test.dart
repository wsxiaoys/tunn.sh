import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/attach_reset_preamble_detector.dart';

void main() {
  group('AttachResetPreambleDetector', () {
    test('detects CSI 2 J, CSI 3 J, and ESC c in leading control preamble', () {
      for (final seq in const ['\x1b[2J', '\x1b[3J', '\x1bc']) {
        final detector = AttachResetPreambleDetector();
        expect(detector.inspect('\x1b[?1049h$seq'), isTrue);
        expect(detector.isDone, isTrue);
      }
    });

    test('stops once printable output is encountered', () {
      final detector = AttachResetPreambleDetector();
      expect(detector.inspect('hello\x1b[2J'), isFalse);
      expect(detector.isDone, isTrue);
      expect(detector.inspect('\x1b[2J'), isFalse);
    });

    test('detects reset split across chunks and resets cleanly', () {
      final detector = AttachResetPreambleDetector();
      expect(detector.inspect('\x1b[?1049h\x1b['), isFalse);
      expect(detector.isDone, isFalse);
      expect(detector.inspect('2J'), isTrue);
      expect(detector.isDone, isTrue);

      detector.reset();
      expect(detector.isDone, isFalse);
      expect(detector.inspect('\x1b]0;title\x07\x1bc'), isTrue);
    });

    test('stops after exceeding budget', () {
      final detector = AttachResetPreambleDetector();
      final padding = '\r' * 512;
      expect(detector.inspect('$padding\x1b[2J'), isFalse);
      expect(detector.isDone, isTrue);
    });
  });
}
