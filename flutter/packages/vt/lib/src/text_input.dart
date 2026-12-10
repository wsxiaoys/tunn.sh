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
  final ValueChanged<String?>? onComposing;
  final ValueChanged<TextInputAction> onAction;
  final FocusOnKeyEventCallback onKeyEvent;

  @override
  State<VtTextInput> createState() => VtTextInputState();
}

/// State for [VtTextInput], managing the active [TextInputConnection].
class VtTextInputState extends State<VtTextInput> with TextInputClient {
  TextInputConnection? _connection;

  late TextEditingValue _currentEditingState = _initEditingState;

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

  @override
  void initState() {
    super.initState();
    widget.focusNode.addListener(_onFocusChange);
  }

  @override
  void didUpdateWidget(covariant VtTextInput oldWidget) {
    super.didUpdateWidget(oldWidget);

    if (widget.focusNode != oldWidget.focusNode) {
      oldWidget.focusNode.removeListener(_onFocusChange);
      widget.focusNode.addListener(_onFocusChange);
    }

    if (!_shouldCreateInputConnection) {
      _closeInputConnectionIfNeeded();
    } else if (oldWidget.readOnly && widget.focusNode.hasFocus) {
      _openInputConnection();
    } else if (hasInputConnection) {
      final configChanged =
          widget.inputType != oldWidget.inputType ||
          widget.inputAction != oldWidget.inputAction ||
          widget.keyboardAppearance != oldWidget.keyboardAppearance;
      if (configChanged) {
        _connection!.updateConfig(_inputConfiguration);
      }
      if (widget.deleteDetection != oldWidget.deleteDetection) {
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
      _currentEditingState = _initEditingState;
      _connection = TextInput.attach(this, _inputConfiguration);
      _connection!.show();
      _connection!.setEditingState(_initEditingState);
    }
  }

  void _closeInputConnectionIfNeeded() {
    if (_connection != null && _connection!.attached) {
      _connection!.close();
    }
    _connection = null;
  }

  KeyEventResult _onKeyEvent(FocusNode focusNode, KeyEvent event) {
    if (_currentEditingState.composing.isCollapsed) {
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

  @override
  void updateEditingValue(TextEditingValue value) {
    _currentEditingState = value;

    if (!value.composing.isCollapsed) {
      widget.onComposing?.call(value.composing.textInside(value.text));
      return;
    }

    widget.onComposing?.call(null);

    if (value.text.length < _initEditingState.text.length) {
      widget.onDelete();
    } else if (value.text.length > _initEditingState.text.length) {
      final delta = value.text.substring(_initEditingState.text.length);
      if (delta.isNotEmpty) {
        widget.onInsert(delta);
      }
    }

    if (_currentEditingState.composing.isCollapsed &&
        _currentEditingState.text != _initEditingState.text) {
      _currentEditingState = _initEditingState;
      _connection?.setEditingState(_initEditingState);
    }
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
