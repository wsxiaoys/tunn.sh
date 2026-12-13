import 'package:flutter/services.dart';
import 'package:flutter/widgets.dart';

/// Internal [TextInputClient] wrapper that bridges Flutter's soft keyboard /
/// IME channel into [VtTerminalView] while keeping hardware [Focus] key-event
/// handling intact.
class VtTextInput extends StatefulWidget {
  const VtTextInput({
    super.key,
    required this.child,
    required this.focusNode,
    this.autofocus = false,
    this.readOnly = false,
    this.inputType = TextInputType.text,
    this.inputAction = TextInputAction.newline,
    this.keyboardAppearance = Brightness.dark,
    this.deleteDetection = false,
    required this.onInsert,
    required this.onDelete,
    this.onMoveCursorLeft,
    this.onComposing,
    required this.onAction,
    required this.onKeyEvent,
  });

  final Widget child;
  final FocusNode focusNode;
  final bool autofocus;
  final bool readOnly;
  final TextInputType inputType;
  final TextInputAction inputAction;
  final Brightness keyboardAppearance;
  final bool deleteDetection;
  final ValueChanged<String> onInsert;
  final VoidCallback onDelete;
  final VoidCallback? onMoveCursorLeft;
  final ValueChanged<String?>? onComposing;
  final ValueChanged<TextInputAction> onAction;
  final FocusOnKeyEventCallback onKeyEvent;

  @override
  State<VtTextInput> createState() => VtTextInputState();
}

/// State for [VtTextInput], managing the active [TextInputConnection].
class VtTextInputState extends State<VtTextInput> with TextInputClient {
  static const _knownAutoPairs = <String>{
    // ASCII auto-pairs.
    '()',
    '[]',
    '{}',
    '<>',
    '""',
    "''",
    '``',
    // CJK / fullwidth auto-pairs.
    '（）',
    '【】',
    '「」',
    '『』',
    '《》',
    '〈〉',
    '“”',
    '‘’',
    '〔〕',
  };

  TextInputConnection? _connection;

  late TextEditingValue _currentEditingState = _initEditingState;

  TextEditingValue? _lastCommittedValue;
  String? _lastCommittedDelta;
  int _lastCommittedSentinelLen = 0;
  bool _lastCommittedMovedCursorLeft = false;

  static bool _isKnownAutoPair(String? text) =>
      text != null && _knownAutoPairs.contains(text);

  void _clearLastCommitted() {
    _lastCommittedValue = null;
    _lastCommittedDelta = null;
    _lastCommittedSentinelLen = 0;
    _lastCommittedMovedCursorLeft = false;
  }

  bool get hasInputConnection => _connection != null && _connection!.attached;

  bool get _shouldCreateInputConnection => !widget.readOnly;

  TextEditingValue get _initEditingState => widget.deleteDetection
      ? const TextEditingValue(
          text: '  ',
          selection: TextSelection.collapsed(offset: 2),
        )
      : const TextEditingValue(
          selection: TextSelection.collapsed(offset: 0),
        );

  TextInputConfiguration get _inputConfiguration => TextInputConfiguration(
    inputType: widget.inputType,
    inputAction: widget.inputAction,
    keyboardAppearance: widget.keyboardAppearance,
    autocorrect: false,
    enableSuggestions: false,
    enableIMEPersonalizedLearning: false,
  );

  bool _isComposing(TextEditingValue value) =>
      value.composing.isValid && !value.composing.isCollapsed;

  @override
  void initState() {
    super.initState();
    widget.focusNode.addListener(_onFocusChange);
    if (widget.focusNode.hasFocus && _shouldCreateInputConnection) {
      _openInputConnection();
    }
  }

  @override
  void didUpdateWidget(covariant VtTextInput oldWidget) {
    super.didUpdateWidget(oldWidget);

    final focusNodeChanged = widget.focusNode != oldWidget.focusNode;
    if (focusNodeChanged) {
      oldWidget.focusNode.removeListener(_onFocusChange);
      widget.focusNode.addListener(_onFocusChange);
    }

    final wasAttached = hasInputConnection;
    if (!_shouldCreateInputConnection ||
        (focusNodeChanged && !widget.focusNode.hasFocus)) {
      _closeInputConnectionIfNeeded();
    } else if ((oldWidget.readOnly || focusNodeChanged) &&
        widget.focusNode.hasFocus) {
      _openInputConnection();
    }

    if (wasAttached && hasInputConnection) {
      final configChanged =
          widget.inputType != oldWidget.inputType ||
          widget.inputAction != oldWidget.inputAction ||
          widget.keyboardAppearance != oldWidget.keyboardAppearance;
      if (configChanged) {
        _connection!.updateConfig(_inputConfiguration);
      }
      if (widget.deleteDetection != oldWidget.deleteDetection) {
        _clearLastCommitted();
        _currentEditingState = _initEditingState;
        _connection!.setEditingState(_initEditingState);
      }
    }
  }

  @override
  void dispose() {
    widget.focusNode.removeListener(_onFocusChange);
    _closeInputConnectionIfNeeded();
    super.dispose();
  }

  /// Requests focus and opens/shows the soft keyboard connection.
  void requestKeyboard() {
    if (widget.focusNode.hasFocus) {
      _openInputConnection();
    } else {
      widget.focusNode.requestFocus();
    }
  }

  /// Closes the active soft keyboard connection if attached.
  void closeKeyboard() {
    _closeInputConnectionIfNeeded();
  }

  void _onFocusChange() {
    _openOrCloseInputConnectionIfNeeded();
  }

  void _openOrCloseInputConnectionIfNeeded() {
    if (widget.focusNode.hasFocus && widget.focusNode.consumeKeyboardToken()) {
      _openInputConnection();
    } else if (!widget.focusNode.hasFocus) {
      _closeInputConnectionIfNeeded();
    }
  }

  void _openInputConnection() {
    if (!_shouldCreateInputConnection) {
      return;
    }

    if (hasInputConnection) {
      _connection!.show();
    } else {
      _clearLastCommitted();
      _currentEditingState = _initEditingState;
      _connection = TextInput.attach(this, _inputConfiguration);
      _connection!.setEditingState(_initEditingState);
      _connection!.show();
    }
  }

  void _clearComposingIfNeeded() {
    if (_isComposing(_currentEditingState)) {
      widget.onComposing?.call(null);
    }
    _clearLastCommitted();
    _currentEditingState = _initEditingState;
  }

  void _closeInputConnectionIfNeeded() {
    if (_connection != null && _connection!.attached) {
      _connection!.close();
    }
    _connection = null;
    _clearComposingIfNeeded();
  }

  KeyEventResult _onKeyEvent(FocusNode focusNode, KeyEvent event) {
    if (!_isComposing(_currentEditingState)) {
      return widget.onKeyEvent(focusNode, event);
    }
    return KeyEventResult.skipRemainingHandlers;
  }

  @override
  Widget build(BuildContext context) {
    return Focus(
      focusNode: widget.focusNode,
      autofocus: widget.autofocus,
      onKeyEvent: _onKeyEvent,
      child: widget.child,
    );
  }

  @override
  TextEditingValue? get currentTextEditingValue => _currentEditingState;

  @override
  AutofillScope? get currentAutofillScope => null;

  void _resetEditingStateIfNeeded() {
    if (!_isComposing(_currentEditingState) &&
        _currentEditingState != _initEditingState) {
      _currentEditingState = _initEditingState;
      if (hasInputConnection) {
        _connection!.setEditingState(_initEditingState);
      }
    }
  }

  @override
  void updateEditingValue(TextEditingValue value) {
    _currentEditingState = value;

    if (_isComposing(value)) {
      _clearLastCommitted();
      widget.onComposing?.call(value.composing.textInside(value.text));
      return;
    }

    widget.onComposing?.call(null);

    // Suppress duplicate insertion when an IME sends a second selection-only
    // callback on the stale pre-reset text before the platform processes our
    // reset to _initEditingState (common with iOS/macOS CJK & ASCII auto-pair).
    final lastCommitted = _lastCommittedValue;
    if (lastCommitted != null &&
        value.text == lastCommitted.text &&
        value.selection != lastCommitted.selection) {
      final shouldMoveLeft =
          !_lastCommittedMovedCursorLeft &&
          _isKnownAutoPair(_lastCommittedDelta) &&
          value.selection.isCollapsed &&
          value.selection.baseOffset == _lastCommittedSentinelLen + 1;
      _clearLastCommitted();
      if (shouldMoveLeft) {
        widget.onMoveCursorLeft?.call();
      }
      _resetEditingStateIfNeeded();
      return;
    }

    _clearLastCommitted();

    final sentinel = _initEditingState.text;
    if (value.text == sentinel) {
      _resetEditingStateIfNeeded();
      return;
    }

    String? insertedDelta;
    var insertedPrefixLen = 0;
    if (sentinel.isNotEmpty && value.text.startsWith(sentinel)) {
      final delta = value.text.substring(sentinel.length);
      if (delta.isNotEmpty) {
        insertedDelta = delta;
        insertedPrefixLen = sentinel.length;
      }
    } else if (sentinel.isNotEmpty && sentinel.startsWith(value.text)) {
      widget.onDelete();
    } else if (sentinel.isNotEmpty && value.text.endsWith(sentinel)) {
      final delta = value.text.substring(0, value.text.length - sentinel.length);
      if (delta.isNotEmpty) {
        insertedDelta = delta;
        insertedPrefixLen = 0;
      }
    } else if (value.text.isNotEmpty) {
      insertedDelta = value.text;
      insertedPrefixLen = 0;
    }

    if (insertedDelta != null) {
      widget.onInsert(insertedDelta);
      final movedCursorLeft =
          _isKnownAutoPair(insertedDelta) &&
          value.selection.isCollapsed &&
          value.selection.baseOffset == insertedPrefixLen + 1;
      if (movedCursorLeft) {
        widget.onMoveCursorLeft?.call();
      }
      _lastCommittedValue = value;
      _lastCommittedDelta = insertedDelta;
      _lastCommittedSentinelLen = insertedPrefixLen;
      _lastCommittedMovedCursorLeft = movedCursorLeft;
    }

    _resetEditingStateIfNeeded();
  }

  @override
  void performAction(TextInputAction action) {
    widget.onAction(action);
  }

  @override
  void updateFloatingCursor(RawFloatingCursorPoint point) {}

  @override
  void showAutocorrectionPromptRect(int start, int end) {}

  @override
  void connectionClosed() {
    _connection = null;
    _clearComposingIfNeeded();
  }

  @override
  void performPrivateCommand(String action, Map<String, dynamic> data) {}

  @override
  void insertTextPlaceholder(Size size) {}

  @override
  void removeTextPlaceholder() {}

  @override
  void showToolbar() {}
}
