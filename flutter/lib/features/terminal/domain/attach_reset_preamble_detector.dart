/// Inspects the leading control preamble of a silently reconnected stdout
/// stream to detect a muxer attach full-screen reset (`CSI 2 J`, `CSI 3 J`, or
/// `ESC c`) before any printable output appears.
///
/// Bounded to [_maxBudget] code units and stops immediately once any printable
/// character is encountered, so a plain shell's output is never cleared and
/// subsequent in-session `clear` commands are ignored.
class AttachResetPreambleDetector {
  static const int _maxBudget = 512;

  _PreambleState _state = _PreambleState.ground;
  final StringBuffer _csiParams = StringBuffer();
  bool _csiHasIntermediate = false;
  int _inspectedUnits = 0;
  bool _done = false;
  int _markerEnd = -1;

  bool get isDone => _done;
  int get resetMarkerEnd => _markerEnd;

  void reset() {
    _state = _PreambleState.ground;
    _csiParams.clear();
    _csiHasIntermediate = false;
    _inspectedUnits = 0;
    _done = false;
    _markerEnd = -1;
  }

  bool inspect(String chunk) {
    if (_done) {
      return false;
    }
    for (var i = 0; i < chunk.length; i += 1) {
      if (_inspectedUnits >= _maxBudget) {
        _done = true;
        return false;
      }
      _inspectedUnits += 1;
      final code = chunk.codeUnitAt(i);
      switch (_state) {
        case _PreambleState.ground:
          if (code == 0x1b) {
            _state = _PreambleState.sawEsc;
          } else if (code < 0x20 || code == 0x7f) {
            // C0 control or DEL: stay in ground state.
          } else {
            _done = true;
            return false;
          }
        case _PreambleState.sawEsc:
          if (_handleEscNext(code)) {
            _markerEnd = i + 1;
            return true;
          }
        case _PreambleState.escIntermediate:
          if (code >= 0x20 && code <= 0x2f) {
            // Additional intermediate byte.
          } else if (code == 0x1b) {
            _state = _PreambleState.sawEsc;
          } else if (code < 0x20) {
            if (code == 0x18 || code == 0x1a) {
              _state = _PreambleState.ground;
            }
          } else {
            _state = _PreambleState.ground;
          }
        case _PreambleState.csi:
          if (code >= 0x30 && code <= 0x3f) {
            if (_csiParams.length < 16) {
              _csiParams.writeCharCode(code);
            }
          } else if (code >= 0x20 && code <= 0x2f) {
            _csiHasIntermediate = true;
          } else if (code >= 0x40 && code <= 0x7e) {
            final params = _csiParams.toString();
            final hasIntermediate = _csiHasIntermediate;
            _csiParams.clear();
            _csiHasIntermediate = false;
            _state = _PreambleState.ground;
            if (code == 0x4a /* J */ &&
                !hasIntermediate &&
                (params == '2' || params == '3')) {
              _done = true;
              _markerEnd = i + 1;
              return true;
            }
          } else if (code == 0x1b) {
            _csiParams.clear();
            _csiHasIntermediate = false;
            _state = _PreambleState.sawEsc;
          } else if (code == 0x18 || code == 0x1a) {
            _csiParams.clear();
            _csiHasIntermediate = false;
            _state = _PreambleState.ground;
          }
        case _PreambleState.osc:
          if (code == 0x07 || code == 0x9c) {
            _state = _PreambleState.ground;
          } else if (code == 0x1b) {
            _state = _PreambleState.oscSawEsc;
          } else if (code == 0x18 || code == 0x1a) {
            _state = _PreambleState.ground;
          }
        case _PreambleState.oscSawEsc:
          if (code == 0x5c /* \ */ || code == 0x07) {
            _state = _PreambleState.ground;
          } else if (code == 0x1b) {
            _state = _PreambleState.oscSawEsc;
          } else if (code == 0x18 || code == 0x1a) {
            _state = _PreambleState.ground;
          } else {
            // Abort the unterminated OSC and process `code` as the next byte
            // after ESC (matching VT500 / EscapeParser._consumeOsc).
            if (_handleEscNext(code)) {
              _markerEnd = i + 1;
              return true;
            }
          }
        case _PreambleState.stringSeq:
          if (code == 0x9c) {
            _state = _PreambleState.ground;
          } else if (code == 0x1b) {
            _state = _PreambleState.stringSeqSawEsc;
          } else if (code == 0x18 || code == 0x1a) {
            _state = _PreambleState.ground;
          }
        case _PreambleState.stringSeqSawEsc:
          if (code == 0x5c /* \ */) {
            _state = _PreambleState.ground;
          } else if (code == 0x1b) {
            _state = _PreambleState.stringSeqSawEsc;
          } else if (code == 0x18 || code == 0x1a) {
            _state = _PreambleState.ground;
          } else {
            _state = _PreambleState.stringSeq;
          }
      }
    }
    return false;
  }

  bool _handleEscNext(int code) {
    if (code == 0x63 /* c */) {
      _done = true;
      return true;
    } else if (code == 0x5b /* [ */) {
      _csiParams.clear();
      _csiHasIntermediate = false;
      _state = _PreambleState.csi;
    } else if (code == 0x5d /* ] */) {
      _state = _PreambleState.osc;
    } else if (code == 0x50 /* P */ ||
        code == 0x58 /* X */ ||
        code == 0x5e /* ^ */ ||
        code == 0x5f /* _ */) {
      _state = _PreambleState.stringSeq;
    } else if (code >= 0x20 && code <= 0x2f) {
      _state = _PreambleState.escIntermediate;
    } else if (code == 0x1b) {
      _state = _PreambleState.sawEsc;
    } else {
      _state = _PreambleState.ground;
    }
    return false;
  }
}

enum _PreambleState {
  ground,
  sawEsc,
  escIntermediate,
  csi,
  osc,
  oscSawEsc,
  stringSeq,
  stringSeqSawEsc,
}
