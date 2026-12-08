import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';

void main() {
  group('NetcheckResult.tryParse', () {
    test('reads the NAT, mapped endpoint and relay edge', () {
      final result = NetcheckResult.tryParse(
        '{"nat":"cone","external":"1.2.3.4:5678",'
        '"relay":{"host":"tunn.sh","rtt_ms":18,"region":"sjc"}}',
      );
      expect(result, isNotNull);
      expect(result!.nat, 'cone');
      expect(result.external, '1.2.3.4:5678');
      expect(result.relayRtt, const Duration(milliseconds: 18));
      expect(result.relayRegion, 'sjc');
    });

    test('tolerates a partial report', () {
      final result = NetcheckResult.tryParse(
        '{"nat":"","relay":{"host":"tunn.sh","error":"dial: timeout"}}',
      );
      expect(result, isNotNull);
      expect(result!.nat, '');
      expect(result.external, '');
      expect(result.relayRtt, isNull);
      expect(result.relayRegion, '');
    });

    test('keeps the notes the check attached', () {
      final result = NetcheckResult.tryParse(
        '{"nat":"cone","notes":["mapped address is not globally routable"],'
        '"relay":{"host":"tunn.sh"}}',
      );
      expect(result!.notes, ['mapped address is not globally routable']);
    });

    test('is null for an error object or malformed reply', () {
      expect(NetcheckResult.tryParse('{"error":"the tunn dial bridge is unavailable"}'), isNull);
      expect(NetcheckResult.tryParse('not json'), isNull);
    });
  });
}
