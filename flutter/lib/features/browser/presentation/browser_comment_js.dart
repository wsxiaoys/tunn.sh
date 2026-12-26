import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';

/// A text or DOM element selection captured from a live Browser WebView.
@immutable
class BrowserPageSelection {
  const BrowserPageSelection({
    required this.selectedText,
    required this.selector,
    required this.kind,
  });

  final String selectedText;
  final String selector;
  final TerminalInlineCommentKind kind;

  @override
  bool operator ==(Object other) =>
      other is BrowserPageSelection &&
      other.selectedText == selectedText &&
      other.selector == selector &&
      other.kind == kind;

  @override
  int get hashCode => Object.hash(selectedText, selector, kind);

  @override
  String toString() =>
      'BrowserPageSelection($kind, "$selectedText", $selector)';
}

/// JavaScript snippet that reads the current `window.getSelection()` and
/// returns a JSON payload `{selectedText, selector, targetKind}` or `null`.
const String browserReadSelectionJs = r'''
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
/// `window.__tunnBrowserPicker.picked` without triggering page click actions.
const String browserEnableElementPickerJs = r'''
(function () {
  if (window.__tunnBrowserPicker && window.__tunnBrowserPicker.disable) {
    window.__tunnBrowserPicker.disable();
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
  overlay.setAttribute('data-tunn-browser-picker', 'overlay');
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
    if (window.__tunnBrowserPicker) {
      window.__tunnBrowserPicker.picked = JSON.stringify({
        selectedText: describeElement(target),
        selector: buildSelector(target),
        targetKind: 'element'
      });
    }
  }
  document.addEventListener('pointermove', onMove, true);
  document.addEventListener('touchstart', onMove, true);
  document.addEventListener('click', onClick, true);
  window.__tunnBrowserPicker = {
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
const String browserDisableElementPickerJs = r'''
(function () {
  if (window.__tunnBrowserPicker) {
    if (typeof window.__tunnBrowserPicker.disable === 'function') {
      window.__tunnBrowserPicker.disable();
    }
    delete window.__tunnBrowserPicker;
  }
  return 'ok';
})();
''';

/// JavaScript snippet that consumes and returns the last picked element JSON
/// payload from `window.__tunnBrowserPicker.picked`, or `null` if none.
const String browserConsumePickedElementJs = r'''
(function () {
  var picker = window.__tunnBrowserPicker;
  if (!picker || !picker.picked) { return null; }
  var payload = picker.picked;
  picker.picked = null;
  return payload;
})();
''';

/// Parses the JSON string returned by [browserReadSelectionJs] or
/// [browserConsumePickedElementJs] into a [BrowserPageSelection].
///
/// Returns `null` when [raw] is null, blank, `'null'`, invalid JSON, or does
/// not contain a non-empty `selectedText`.
BrowserPageSelection? parseBrowserSelectionJson(
  String? raw, {
  required TerminalInlineCommentKind defaultKind,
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
  final kind = switch (rawKind) {
    'text' => TerminalInlineCommentKind.text,
    'element' => TerminalInlineCommentKind.element,
    'screenshot' => TerminalInlineCommentKind.screenshot,
    _ => defaultKind,
  };

  return BrowserPageSelection(
    selectedText: selectedText,
    selector: selector,
    kind: kind,
  );
}
