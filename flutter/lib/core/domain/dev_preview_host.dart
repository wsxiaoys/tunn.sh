import 'package:flutter/foundation.dart';

/// Host capabilities injected into the in-terminal Dev Preview for bookmarking
/// and per-origin `Host: localhost` rewriting.
///
/// Each capability is independently nullable so callers that only supply a
/// subset disable only the omitted affordances.
abstract class DevPreviewHost {
  const DevPreviewHost();

  /// Composes a [DevPreviewHost] from an optional subset of callbacks.
  const factory DevPreviewHost.callbacks({
    void Function(String url, {String? title})? onBookmarkPreview,
    bool Function(String url)? isPreviewBookmarked,
    Listenable? previewBookmarkListenable,
    bool Function(String url)? resolvePreviewRewriteHost,
    void Function(String url, bool enabled)? onPreviewRewriteHostChanged,
  }) = _CallbackDevPreviewHost;

  /// Delegates all capabilities to [base], overriding [onBookmarkPreview] when
  /// provided.
  factory DevPreviewHost.override(
    DevPreviewHost base, {
    void Function(String url, {String? title})? onBookmarkPreview,
  }) => _OverrideDevPreviewHost(base, onBookmarkPreview);

  /// Bookmarks or unbookmarks a Dev Preview URL in the unified Browser list.
  /// When `null`, the bookmark button in the Dev Preview top bar is disabled.
  void Function(String url, {String? title})? get onBookmarkPreview;

  /// Returns whether a Dev Preview URL is currently bookmarked.
  /// When `null`, the preview is treated as unbookmarked (`false`).
  bool Function(String url)? get isPreviewBookmarked;

  /// Notifies when bookmark state changes so an open Dev Preview updates its
  /// star icon reactively.
  Listenable? get previewBookmarkListenable;

  /// Resolves whether a Dev Preview URL should rewrite its HTTP `Host` header
  /// to `localhost`, registering the origin with the shared Browser workspace.
  bool Function(String url)? get resolvePreviewRewriteHost;

  /// Persists and syncs a user-initiated Host-rewrite toggle for a Dev Preview
  /// URL.
  void Function(String url, bool enabled)? get onPreviewRewriteHostChanged;
}

class _CallbackDevPreviewHost extends DevPreviewHost {
  const _CallbackDevPreviewHost({
    this.onBookmarkPreview,
    this.isPreviewBookmarked,
    this.previewBookmarkListenable,
    this.resolvePreviewRewriteHost,
    this.onPreviewRewriteHostChanged,
  });

  @override
  final void Function(String url, {String? title})? onBookmarkPreview;

  @override
  final bool Function(String url)? isPreviewBookmarked;

  @override
  final Listenable? previewBookmarkListenable;

  @override
  final bool Function(String url)? resolvePreviewRewriteHost;

  @override
  final void Function(String url, bool enabled)? onPreviewRewriteHostChanged;
}

class _OverrideDevPreviewHost extends DevPreviewHost {
  const _OverrideDevPreviewHost(this._base, this._onBookmarkPreview);

  final DevPreviewHost _base;
  final void Function(String url, {String? title})? _onBookmarkPreview;

  @override
  void Function(String url, {String? title})? get onBookmarkPreview =>
      _onBookmarkPreview ?? _base.onBookmarkPreview;

  @override
  bool Function(String url)? get isPreviewBookmarked =>
      _base.isPreviewBookmarked;

  @override
  Listenable? get previewBookmarkListenable => _base.previewBookmarkListenable;

  @override
  bool Function(String url)? get resolvePreviewRewriteHost =>
      _base.resolvePreviewRewriteHost;

  @override
  void Function(String url, bool enabled)? get onPreviewRewriteHostChanged =>
      _base.onPreviewRewriteHostChanged;
}
