part of 'app_shell.dart';

class _OwnedSlot<T extends Object> {
  _OwnedSlot({
    required this.create,
    required this.disposeOwned,
    this.onAcquireOwned,
    this.onAttach,
    this.onAttachBorrowed,
    this.onDetach,
    this.onReleaseBorrowed,
  });

  final T Function() create;
  final void Function(T value) disposeOwned;
  final void Function(T value)? onAcquireOwned;
  final void Function(T value)? onAttach;
  final void Function(T value)? onAttachBorrowed;
  final void Function(T value)? onDetach;
  final void Function(T value)? onReleaseBorrowed;

  T? _provided;
  T? _value;
  bool _owned = false;

  T get value => _value!;
  T? get ownedValue => _owned ? _value : null;

  void init(T? provided) {
    _provided = provided;
    if (provided != null) {
      _value = provided;
      _owned = false;
      onAttachBorrowed?.call(provided);
    } else {
      final created = create();
      _value = created;
      _owned = true;
      onAcquireOwned?.call(created);
    }
    onAttach?.call(_value!);
  }

  /// Rebinds the slot if [provided] changed, disposing any previously owned
  /// instance. Returns true when rebound.
  bool sync(T? provided) {
    if (provided == _provided) {
      return false;
    }
    releaseForRebind();
    init(provided);
    return true;
  }

  void releaseForRebind() {
    _release(forDispose: false);
  }

  void dispose() {
    _release(forDispose: true);
  }

  void _release({required bool forDispose}) {
    final current = _value;
    if (current == null) return;
    onDetach?.call(current);
    if (_owned) {
      disposeOwned(current);
    } else if (forDispose) {
      onReleaseBorrowed?.call(current);
    }
    _value = null;
    _provided = null;
    _owned = false;
  }
}

class _UnavailableNetcheckProbe implements NetcheckProbe {
  const _UnavailableNetcheckProbe();

  @override
  Future<NetcheckResult> run(String relay) => Future<NetcheckResult>.error(
    const AppFailure('The tunn dial bridge is unavailable.'),
  );
}

class _UnavailablePingProbe implements PingProbe {
  const _UnavailablePingProbe();

  @override
  Future<PingResult> run({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) => Future<PingResult>.error(
    const AppFailure('The tunn dial bridge is unavailable.'),
  );
}
