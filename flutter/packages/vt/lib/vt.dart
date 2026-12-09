/// tunn.sh terminal viewport package: drives our renderer from
/// `ghostty_dart`'s `RenderState` read path.
library;

export 'package:ghostty_dart/ghostty_dart.dart'
    show
        CellWidth,
        GridPoint,
        ImageLayer,
        ImageProtocol,
        KittyImageFormat,
        KittyPlacementKind,
        RenderCursor,
        RenderDirtyState,
        UnderlineStyle,
        ViewportScroll,
        ViewportScrollbar,
        VtCursorStyle;

export 'src/image_layer.dart' show TerminalImageLayer, VtImagePixelResolver;
export 'src/paragraph_cache.dart' show ParagraphCache;
export 'src/terminal_painter.dart' show TerminalPainter;
export 'src/terminal_text_style.dart' show TerminalStyle;
export 'src/terminal_theme.dart' show TerminalTheme;
export 'src/viewport_model.dart'
    show
        VtCellAttributes,
        VtFrame,
        VtFrameRow,
        VtImagePixels,
        VtImagePlacement,
        VtViewport;
