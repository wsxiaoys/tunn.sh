/// Formats a byte count using base-1024 units (`B`, `KB`, `MB`, `GB`, `TB`).
///
/// - [kbIntegerThreshold] controls when `KB` values drop their fractional digit
///   (default `100` for upload sizes; `10` for compact debug-log labels).
/// - When [capAtMegabytes] is `true`, values `>= 1 MiB` stay in `MB` with one
///   decimal place.
String formatBinaryByteSize(
  int bytes, {
  int kbIntegerThreshold = 100,
  bool capAtMegabytes = false,
}) {
  if (bytes < 1024) {
    return '$bytes B';
  }
  const units = <String>['KB', 'MB', 'GB', 'TB'];
  final maxUnitIndex = capAtMegabytes ? 1 : units.length - 1;
  var value = bytes / 1024;
  var unit = 0;
  while (value >= 1024 && unit < maxUnitIndex) {
    value /= 1024;
    unit += 1;
  }
  if (capAtMegabytes && unit == 1) {
    return '${value.toStringAsFixed(1)} MB';
  }
  final threshold = unit == 0 ? kbIntegerThreshold : 100;
  return '${value.toStringAsFixed(value >= threshold ? 0 : 1)} ${units[unit]}';
}
