/// tunn.sh terminal viewport package: drives our renderer from
/// `ghostty_dart`'s `RenderState` read path.
library;

export 'package:ghostty_dart/ghostty_dart.dart'
    show
        CellWidth,
        ClipboardLocation,
        GridPoint,
        ImageLayer,
        ImageProtocol,
        KeyAction,
        KeyModifiers,
        KittyImageFormat,
        KittyKeyboardFlags,
        KittyPlacementKind,
        OptionAsAlt,
        PasteResult,
        PasteSource,
        PointSpace,
        RenderCursor,
        RenderDirtyState,
        SelectionOrder,
        UnderlineStyle,
        ViewportScroll,
        ViewportScrollbar,
        VtCursorStyle,
        VtKey,
        VtKeyEvent,
        VtSelection,
        VtTerminal,
        VtTerminalSelection;

export 'src/image_layer.dart' show TerminalImageLayer, VtImagePixelResolver;
export 'src/input.dart' show VtKeyEventMapper, VtKeyboard;
export 'src/paragraph_cache.dart' show ParagraphCache;
export 'src/terminal_painter.dart' show TerminalPainter;
export 'src/terminal_text_style.dart' show TerminalStyle;
export 'src/terminal_theme.dart' show TerminalTheme;
export 'src/terminal_view.dart'
    show
        VtCellOffset,
        VtFilePathTapTarget,
        VtSelectionMode,
        VtTapTarget,
        VtTapTargetResolver,
        VtTerminalView,
        VtTerminalViewState,
        VtUrlTapTarget;
export 'src/viewport_model.dart'
    show
        VtCellAttributes,
        VtFrame,
        VtFrameRow,
        VtImagePixels,
        VtImagePlacement,
        VtViewport;
