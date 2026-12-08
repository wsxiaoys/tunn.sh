import 'dart:async';

import 'package:flutter/widgets.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

/// Binds a terminal compose [TextEditingController] to a [ComposeDraftStore],
/// managing store ownership, initial hydration, transient tab-id migration,
/// scope switching, and lifecycle flushing.
class TerminalComposeDraftBinder {
  TerminalComposeDraftBinder({
    required this._composeController,
    required this._isMounted,
    ComposeDraftStore? initialStore,
  }) {
    _attachStore(initialStore);
    _composeController.addListener(_handleComposeTextChanged);
  }

  final TextEditingController _composeController;
  final bool Function() _isMounted;

  late ComposeDraftStore _draftStore;
  late bool _ownsDraftStore;
  String? _scopeKey;
  String? _hostId;
  String? _tabId;
  String _lastComposeText = '';
  bool _applyingDraft = false;
  bool _hasEditedCurrentScope = false;

  static String scopeKeyOf(TerminalSessionController session) =>
      '${session.host.id}:${session.effectiveActiveTabId ?? ''}';

  String? get scopeKey => _scopeKey;

  String? get hostId => _hostId;

  String? get tabId => _tabId;

  void _attachStore(ComposeDraftStore? provided) {
    _ownsDraftStore = provided == null;
    _draftStore = provided ?? ComposeDraftStore();
    _draftStore.addClearListener(_handleDraftStoreCleared);
  }

  void _handleDraftStoreCleared() {
    _hasEditedCurrentScope = false;
    _applyDraftText('');
  }

  bool _isTransientTabId(String tabId) =>
      tabId.isEmpty || TerminalSessionController.isPendingTabId(tabId);

  void _applyDraftText(String text) {
    _applyingDraft = true;
    try {
      _lastComposeText = text;
      _composeController.value = TextEditingValue(
        text: text,
        selection: TextSelection.collapsed(offset: text.length),
      );
    } finally {
      _applyingDraft = false;
    }
  }

  Future<void> _hydrateInitialDrafts() async {
    final store = _draftStore;
    await store.load();
    if (!_isMounted() || !identical(store, _draftStore)) {
      return;
    }
    final currentScopeKey = _scopeKey;
    if (currentScopeKey == null || _hasEditedCurrentScope) {
      return;
    }
    final saved = store.draftFor(currentScopeKey);
    if (saved != null && saved != _composeController.text) {
      _applyDraftText(saved);
    }
  }

  void _handleComposeTextChanged() {
    if (_applyingDraft) {
      return;
    }
    final text = _composeController.text;
    if (text == _lastComposeText) {
      return;
    }
    _lastComposeText = text;
    _hasEditedCurrentScope = true;
    final currentScopeKey = _scopeKey;
    if (currentScopeKey != null) {
      _draftStore.setDraft(currentScopeKey, text);
    }
  }

  void initialize(TerminalSessionController? initialSession) {
    if (initialSession != null) {
      syncScope(initialSession);
    } else if (!_draftStore.isLoaded) {
      unawaited(_draftStore.load());
    }
  }

  void ensureInitializedFor(TerminalSessionController? active) {
    if (_scopeKey == null && active != null) {
      syncScope(active);
    }
  }

  void syncScope(TerminalSessionController active) {
    final nextHostId = active.host.id;
    final nextTabId = active.effectiveActiveTabId ?? '';
    final nextScopeKey = scopeKeyOf(active);
    final prevScopeKey = _scopeKey;
    final prevHostId = _hostId;
    final prevTabId = _tabId ?? '';

    if (prevScopeKey == null) {
      _scopeKey = nextScopeKey;
      _hostId = nextHostId;
      _tabId = nextTabId;
      _hasEditedCurrentScope = false;
      if (_draftStore.isLoaded) {
        _applyDraftText(_draftStore.draftFor(nextScopeKey) ?? '');
      } else {
        unawaited(_hydrateInitialDrafts());
      }
      return;
    }

    if (nextScopeKey == prevScopeKey) {
      return;
    }

    // Transient disconnect, silent reconnect, post-connect pre-TermState
    // window, or ctrl degradation clears active tabs until live TermState
    // lands. Stay anchored on the last confirmed tab scope so the compose box
    // does not wipe and in-flight edits stay bound to the right tab.
    if (prevHostId == nextHostId &&
        !_isTransientTabId(prevTabId) &&
        nextTabId.isEmpty) {
      return;
    }

    final isTransientHydration =
        prevHostId == nextHostId &&
        _isTransientTabId(prevTabId) &&
        !_isTransientTabId(nextTabId);

    _scopeKey = nextScopeKey;
    _hostId = nextHostId;
    _tabId = nextTabId;

    if (isTransientHydration && _composeController.text.trim().isNotEmpty) {
      final migrated = _draftStore.migrateDraft(
        fromScopeKey: prevScopeKey,
        toScopeKey: nextScopeKey,
        liveText: _composeController.text,
      );
      if (migrated) {
        // Keep the user's live text, cursor, and IME composing state untouched.
        // If disk hasn't finished loading yet, leave `_hasEditedCurrentScope`
        // false until a post-hydration edit occurs so an existing saved draft
        // on disk for `nextScopeKey` can still restore on load completion.
        _hasEditedCurrentScope = _draftStore.isLoaded;
      } else {
        // Target tab already has a saved draft; drop the transient placeholder
        // scope so it never lingers as a zombie draft on next reopen.
        _draftStore.removeDraft(prevScopeKey);
        _hasEditedCurrentScope = false;
        _applyDraftText(_draftStore.draftFor(nextScopeKey) ?? '');
      }
      return;
    }

    if (isTransientHydration) {
      _draftStore.removeDraft(prevScopeKey);
    } else if (_hasEditedCurrentScope) {
      _draftStore.setDraft(prevScopeKey, _composeController.text);
    }
    _hasEditedCurrentScope = false;
    _applyDraftText(_draftStore.draftFor(nextScopeKey) ?? '');
  }

  void clearActiveScope() {
    if (_scopeKey != null) {
      _draftStore.flush().ignore();
      _scopeKey = null;
      _hostId = null;
      _tabId = null;
      _hasEditedCurrentScope = false;
      _applyDraftText('');
    }
  }

  void replaceStore(ComposeDraftStore? nextStore) {
    _draftStore.removeClearListener(_handleDraftStoreCleared);
    _draftStore.flush().ignore();
    if (_ownsDraftStore) {
      _draftStore.dispose();
    }
    _attachStore(nextStore);
    _hasEditedCurrentScope = false;
    final currentScopeKey = _scopeKey;
    if (currentScopeKey != null) {
      if (_draftStore.isLoaded) {
        _applyDraftText(_draftStore.draftFor(currentScopeKey) ?? '');
      } else {
        _applyDraftText('');
        unawaited(_hydrateInitialDrafts());
      }
    } else if (!_draftStore.isLoaded) {
      unawaited(_draftStore.load());
    }
  }

  void deleteCurrentImmediately(String fallbackScopeKey) {
    _draftStore.deleteImmediately(_scopeKey ?? fallbackScopeKey).ignore();
  }

  void flush() {
    _draftStore.flush().ignore();
  }

  void dispose() {
    _composeController.removeListener(_handleComposeTextChanged);
    _draftStore.removeClearListener(_handleDraftStoreCleared);
    _draftStore.flush().ignore();
    if (_ownsDraftStore) {
      _draftStore.dispose();
    }
  }
}
