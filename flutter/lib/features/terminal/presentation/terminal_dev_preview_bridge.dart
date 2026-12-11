import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/widgets.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';

/// A text or DOM element selection captured from the live Dev Preview WebView.
@immutable
class TerminalDevPreviewSelection {
  const TerminalDevPreviewSelection({
    required this.selectedText,
    required this.selector,
    required this.targetKind,
  });

  final String selectedText;
  final String selector;
  final TerminalDevPreviewCommentTargetKind targetKind;

  @override
  bool operator ==(Object other) =>
      other is TerminalDevPreviewSelection &&
      other.selectedText == selectedText &&
      other.selector == selector &&
      other.targetKind == targetKind;

  @override
  int get hashCode => Object.hash(selectedText, selector, targetKind);

  @override
  String toString() =>
      'TerminalDevPreviewSelection($targetKind, "$selectedText", $selector)';
}

/// Feature-decoupled WebView bridge for the in-terminal Dev Preview overlay.
///
/// The `features/terminal` layer depends only on this interface; `lib/app/`
/// provides the production adapter backed by `NativeBrowserView` and the
/// room's SOCKS5 proxy, keeping `features/terminal` decoupled from
/// `features/browser` and `app`.
abstract interface class TerminalDevPreviewWebViewBridge {
  /// Stable identifier of the workspace-owned ephemeral browser tab backing
  /// this bridge, or null when the bridge is standalone/untracked.
  String? get tabId;

  /// Builds the embedded WebView widget for the preview pane.
  Widget buildView(BuildContext context);

  /// Navigates the preview WebView to [url].
  Future<void> loadUrl(String url);

  /// Reloads the current preview page.
  Future<void> reload();

  /// Captures the visible preview viewport as PNG bytes, or null on failure.
  Future<Uint8List?> takeSnapshot();

  /// Reads the current text selection from the page, or null if none is active.
  Future<TerminalDevPreviewSelection?> readTextSelection();

  /// Enables or disables the interactive DOM element picker overlay in the page.
  Future<void> setElementPickerEnabled(bool enabled);

  /// Consumes and returns the most recently picked DOM element, or null if
  /// the user has not tapped an element yet.
  Future<TerminalDevPreviewSelection?> consumePickedElement();

  /// Detaches listeners and view-local state owned by this bridge without
  /// disposing a workspace-owned ephemeral tab (so floated previews stay alive
  /// when leaving `TerminalPage`).
  Future<void> dispose();

  /// Closes and disposes this bridge AND its underlying workspace-owned
  /// ephemeral tab (used when the user closes a non-floated Dev Preview).
  Future<void> close();
}

/// Factory supplied by `app/` (or tests) to construct or reattach a preview
/// WebView bridge. When [tabId] is provided and still alive in the workspace,
/// the factory reattaches to that existing ephemeral tab without reloading.
typedef TerminalDevPreviewBridgeFactory =
    TerminalDevPreviewWebViewBridge Function({
      required String initialUrl,
      required ValueChanged<String>? onUrlChanged,
      String? tabId,
    });

/// JavaScript snippet that reads the current `window.getSelection()` and
/// returns a JSON payload `{selectedText, selector, targetKind}` or `null`.
const String devPreviewReadSelectionJs = r'''
(function () {
  function cssEscape(value) {
    if (window.CSS && typeof window.CSS.escape === 'function') {
      return window.CSS.escape(value);
    }
    return String(value).replace(/([^\w-])/g, '\\$1');
  }
  function buildSelector(el) {
    if (!el || el.nodeType !== 1) { return 'document'; }
    var parts = [];
    var cur = el;
    var depth = 0;
    while (cur && cur.nodeType === 1 && depth < 4) {
      var tag = (cur.tagName || '').toLowerCase();
      if (!tag || tag === 'html') { break; }
      if (cur.id) {
        parts.unshift(tag + '#' + cssEscape(cur.id));
        break;
      }
      var testId = cur.getAttribute ? cur.getAttribute('data-testid') : null;
      if (testId) {
        parts.unshift(tag + '[data-testid="' + String(testId).replace(/"/g, '\\"') + '"]');
        break;
      }
      var part = tag;
      if (typeof cur.className === 'string' && cur.className.trim()) {
        var classes = cur.className.trim().split(/\s+/).filter(function (c) {
          return c && c.indexOf('tunn-') !== 0;
        }).slice(0, 2);
        if (classes.length > 0) {
          part += '.' + classes.map(cssEscape).join('.');
        }
      }
      parts.unshift(part);
      if (tag === 'body') { break; }
      cur = cur.parentElement;
      depth += 1;
    }
    return parts.length > 0 ? parts.join(' > ') : 'document';
  }
  var sel = window.getSelection ? window.getSelection() : null;
  if (!sel || sel.rangeCount === 0) { return null; }
  var text = String(sel.toString() || '').trim();
  if (!text) { return null; }
  var node = sel.anchorNode || sel.getRangeAt(0).commonAncestorContainer;
  var el = node && node.nodeType === 3 ? node.parentElement : node;
  return JSON.stringify({
    selectedText: text.slice(0, 240),
    selector: buildSelector(el),
    targetKind: 'text'
  });
})();
''';

/// JavaScript snippet that enables an interactive DOM element picker overlay
/// on the page. Tapping any element captures its label and CSS selector into
/// `window.__tunnDevPreviewPicker.picked` without triggering page click actions.
const String devPreviewEnableElementPickerJs = r'''
(function () {
  if (window.__tunnDevPreviewPicker && window.__tunnDevPreviewPicker.disable) {
    window.__tunnDevPreviewPicker.disable();
  }
  function cssEscape(value) {
    if (window.CSS && typeof window.CSS.escape === 'function') {
      return window.CSS.escape(value);
    }
    return String(value).replace(/([^\w-])/g, '\\$1');
  }
  function buildSelector(el) {
    if (!el || el.nodeType !== 1) { return 'document'; }
    var parts = [];
    var cur = el;
    var depth = 0;
    while (cur && cur.nodeType === 1 && depth < 4) {
      var tag = (cur.tagName || '').toLowerCase();
      if (!tag || tag === 'html') { break; }
      if (cur.id) {
        parts.unshift(tag + '#' + cssEscape(cur.id));
        break;
      }
      var testId = cur.getAttribute ? cur.getAttribute('data-testid') : null;
      if (testId) {
        parts.unshift(tag + '[data-testid="' + String(testId).replace(/"/g, '\\"') + '"]');
        break;
      }
      var part = tag;
      if (typeof cur.className === 'string' && cur.className.trim()) {
        var classes = cur.className.trim().split(/\s+/).filter(function (c) {
          return c && c.indexOf('tunn-') !== 0;
        }).slice(0, 2);
        if (classes.length > 0) {
          part += '.' + classes.map(cssEscape).join('.');
        }
      }
      parts.unshift(part);
      if (tag === 'body') { break; }
      cur = cur.parentElement;
      depth += 1;
    }
    return parts.length > 0 ? parts.join(' > ') : 'document';
  }
  function describeElement(el) {
    if (!el || el.nodeType !== 1) { return '<element>'; }
    var tag = (el.tagName || 'element').toLowerCase();
    var text = String(el.innerText || el.textContent || '').replace(/\s+/g, ' ').trim();
    if (text) {
      var clipped = text.length > 60 ? text.slice(0, 57) + '...' : text;
      return '<' + tag + '> ' + clipped;
    }
    if (el.id) { return '<' + tag + '#' + el.id + '>'; }
    return '<' + tag + '>';
  }
  var overlay = document.createElement('div');
  overlay.setAttribute('data-tunn-preview-picker', 'overlay');
  overlay.style.position = 'fixed';
  overlay.style.pointerEvents = 'none';
  overlay.style.zIndex = '2147483647';
  overlay.style.border = '2px solid #89b4fa';
  overlay.style.background = 'rgba(137, 180, 250, 0.16)';
  overlay.style.borderRadius = '4px';
  overlay.style.display = 'none';
  overlay.style.boxSizing = 'border-box';
  if (document.documentElement) {
    document.documentElement.appendChild(overlay);
  }
  function highlight(el) {
    if (!el || el === overlay || !el.getBoundingClientRect) { return; }
    var rect = el.getBoundingClientRect();
    overlay.style.left = rect.left + 'px';
    overlay.style.top = rect.top + 'px';
    overlay.style.width = rect.width + 'px';
    overlay.style.height = rect.height + 'px';
    overlay.style.display = 'block';
  }
  function onMove(event) {
    var target = event.target;
    if (target && target !== overlay && target.nodeType === 1) {
      highlight(target);
    }
  }
  function onClick(event) {
    var target = event.target;
    if (!target || target === overlay || target.nodeType !== 1) { return; }
    event.preventDefault();
    event.stopPropagation();
    if (event.stopImmediatePropagation) { event.stopImmediatePropagation(); }
    highlight(target);
    if (window.__tunnDevPreviewPicker) {
      window.__tunnDevPreviewPicker.picked = JSON.stringify({
        selectedText: describeElement(target),
        selector: buildSelector(target),
        targetKind: 'element'
      });
    }
  }
  document.addEventListener('pointermove', onMove, true);
  document.addEventListener('touchstart', onMove, true);
  document.addEventListener('click', onClick, true);
  window.__tunnDevPreviewPicker = {
    picked: null,
    disable: function () {
      document.removeEventListener('pointermove', onMove, true);
      document.removeEventListener('touchstart', onMove, true);
      document.removeEventListener('click', onClick, true);
      if (overlay && overlay.parentNode) {
        overlay.parentNode.removeChild(overlay);
      }
    }
  };
  return 'ok';
})();
''';

/// JavaScript snippet that disables and cleans up the DOM element picker
/// overlay and its listeners.
const String devPreviewDisableElementPickerJs = r'''
(function () {
  if (window.__tunnDevPreviewPicker) {
    if (typeof window.__tunnDevPreviewPicker.disable === 'function') {
      window.__tunnDevPreviewPicker.disable();
    }
    delete window.__tunnDevPreviewPicker;
  }
  return 'ok';
})();
''';

/// JavaScript snippet that consumes and returns the last picked element JSON
/// payload from `window.__tunnDevPreviewPicker.picked`, or `null` if none.
const String devPreviewConsumePickedElementJs = r'''
(function () {
  var picker = window.__tunnDevPreviewPicker;
  if (!picker || !picker.picked) { return null; }
  var payload = picker.picked;
  picker.picked = null;
  return payload;
})();
''';

/// Parses the JSON string returned by [devPreviewReadSelectionJs] or
/// [devPreviewConsumePickedElementJs] into a [TerminalDevPreviewSelection].
///
/// Returns `null` when [raw] is null, blank, `'null'`, invalid JSON, or does
/// not contain a non-empty `selectedText`.
TerminalDevPreviewSelection? parseDevPreviewSelectionJson(
  String? raw, {
  required TerminalDevPreviewCommentTargetKind defaultKind,
}) {
  if (raw == null) return null;
  final trimmed = raw.trim();
  if (trimmed.isEmpty || trimmed == 'null') return null;

  Object? decoded;
  try {
    decoded = jsonDecode(trimmed);
    // Guard against double-encoded JSON strings from platform WebView bridges.
    if (decoded is String) {
      final inner = decoded.trim();
      if (inner.isEmpty || inner == 'null') return null;
      decoded = jsonDecode(inner);
    }
  } on FormatException {
    return null;
  }

  if (decoded is! Map<Object?, Object?>) {
    return null;
  }

  final rawText = decoded['selectedText'];
  final selectedText = rawText is String ? rawText.trim() : '';
  if (selectedText.isEmpty) {
    return null;
  }

  final rawSelector = decoded['selector'];
  final selectorTrimmed = rawSelector is String ? rawSelector.trim() : '';
  final selector = selectorTrimmed.isEmpty ? 'document' : selectorTrimmed;

  final rawKind = decoded['targetKind'];
  final targetKind = switch (rawKind) {
    'text' => TerminalDevPreviewCommentTargetKind.text,
    'element' => TerminalDevPreviewCommentTargetKind.element,
    'screenshot' => TerminalDevPreviewCommentTargetKind.screenshot,
    _ => defaultKind,
  };

  return TerminalDevPreviewSelection(
    selectedText: selectedText,
    selector: selector,
    targetKind: targetKind,
  );
}
