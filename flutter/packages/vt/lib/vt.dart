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
        RgbColor,
        SelectionOrder,
        TerminalMode,
        TerminalScreen,
        UnderlineStyle,
        ViewportScroll,
        ViewportScrollbar,
        VtCursorStyle,
        VtKey,
        VtKeyEvent,
        VtSelection,
        VtTerminal,
        VtTerminalEffects,
        VtTerminalGrid,
        VtTerminalSelection;

export 'src/contrast.dart'
    show
        Oklab,
        contrastRatio,
        flipPanel,
        fromLab,
        isBoxDrawingLine,
        kDefaultMinimumContrastRatio,
        luminance,
        readable,
        toLab;
export 'src/image_layer.dart' show TerminalImageLayer, VtImagePixelResolver;
export 'src/input.dart' show VtKeyEventMapper, VtKeyboard;
export 'src/local_echo.dart'
    show
        LocalEchoCell,
        LocalEchoEngine,
        LocalEchoOverlay,
        LocalEchoTerminalState;
export 'src/paragraph_cache.dart' show ParagraphCache;
export 'src/resize_hold_controller.dart' show TerminalResizeHoldController;
export 'src/terminal_painter.dart' show TerminalPainter;
export 'src/terminal_text_style.dart' show TerminalStyle;
export 'src/terminal_theme.dart' show TerminalTheme;
export 'src/terminal_view.dart'
    show
        VtAlternateScrollEvent,
        VtCellOffset,
        VtFilePathTapTarget,
        VtSelectionContextMenuItemsBuilder,
        VtSelectionMode,
        VtTapTarget,
        VtTapTargetResolver,
        VtTerminalView,
        VtTerminalViewState,
        VtUrlTapTarget,
        decodePercentEncodedPath;
export 'src/viewport_model.dart'
    show
        VtCellAttributes,
        VtFrame,
        VtFrameRow,
        VtImagePixels,
        VtImagePlacement,
        VtViewport;
