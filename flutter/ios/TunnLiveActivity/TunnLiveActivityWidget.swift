import ActivityKit
import SwiftUI
import UIKit
import WidgetKit

private let tunnInboxURL = URL(string: "tunn://inbox")!

/// Option A — Minimalist Numeric Pulse tokens pinned to `AppPalette.tunn` dark
/// and light surfaces (zero App Groups required in v1).
private enum TunnLivePalette {
  static let brandPlate = Color(red: 22.0 / 255.0, green: 22.0 / 255.0, blue: 22.0 / 255.0)
  static let mintDark = Color(red: 125.0 / 255.0, green: 211.0 / 255.0, blue: 168.0 / 255.0)
  static let mintLight = Color(red: 23.0 / 255.0, green: 122.0 / 255.0, blue: 82.0 / 255.0)
  static let coralDark = Color(red: 237.0 / 255.0, green: 148.0 / 255.0, blue: 126.0 / 255.0)
  static let coralLight = Color(red: 173.0 / 255.0, green: 75.0 / 255.0, blue: 37.0 / 255.0)
  static let dangerDark = Color(red: 240.0 / 255.0, green: 113.0 / 255.0, blue: 120.0 / 255.0)
  static let dangerLight = Color(red: 192.0 / 255.0, green: 57.0 / 255.0, blue: 43.0 / 255.0)

  static let textDark = Color(red: 228.0 / 255.0, green: 228.0 / 255.0, blue: 228.0 / 255.0)
  static let subtitleDark = Color(red: 138.0 / 255.0, green: 138.0 / 255.0, blue: 138.0 / 255.0)

  static let textLight = Color(red: 31.0 / 255.0, green: 31.0 / 255.0, blue: 31.0 / 255.0)
  static let subtitleLight = Color(red: 107.0 / 255.0, green: 107.0 / 255.0, blue: 107.0 / 255.0)

  static let adaptiveBackgroundTint = Color(
    uiColor: UIColor { traits in
      if traits.userInterfaceStyle == .dark {
        return UIColor(red: 28.0 / 255.0, green: 28.0 / 255.0, blue: 28.0 / 255.0, alpha: 0.92)
      }
      return UIColor(red: 1.0, green: 1.0, blue: 1.0, alpha: 0.94)
    }
  )

  static let adaptiveActionForeground = Color(
    uiColor: UIColor { traits in
      if traits.userInterfaceStyle == .dark {
        return UIColor(red: 228.0 / 255.0, green: 228.0 / 255.0, blue: 228.0 / 255.0, alpha: 1.0)
      }
      return UIColor(red: 31.0 / 255.0, green: 31.0 / 255.0, blue: 31.0 / 255.0, alpha: 1.0)
    }
  )

  /// Glyph tint inside the dark `#161616` brand plate.
  static func glyphTint(for urgency: TunnLiveActivityUrgency) -> Color {
    switch urgency {
    case .working:
      return mintDark
    case .done:
      return textDark
    case .blocked:
      return coralDark
    case .error:
      return dangerDark
    }
  }

  /// Accent color on dark Dynamic Island surfaces.
  static func islandTint(for urgency: TunnLiveActivityUrgency) -> Color {
    switch urgency {
    case .working:
      return textDark
    case .blocked:
      return coralDark
    case .error:
      return dangerDark
    case .done:
      return mintDark
    }
  }

  /// Accent color adapted to the Lock Screen color scheme.
  static func pillColor(for urgency: TunnLiveActivityUrgency, scheme: ColorScheme) -> Color {
    let isDark = scheme == .dark
    switch urgency {
    case .working:
      return isDark ? textDark.opacity(0.72) : textLight.opacity(0.68)
    case .blocked:
      return isDark ? coralDark : coralLight
    case .error:
      return isDark ? dangerDark : dangerLight
    case .done:
      return isDark ? mintDark : mintLight
    }
  }

  /// Status dot color for non-pill Lock Screen states (`.working` and `.done`).
  static func dotColor(for urgency: TunnLiveActivityUrgency, scheme: ColorScheme) -> Color {
    let isDark = scheme == .dark
    switch urgency {
    case .working:
      return isDark ? textDark.opacity(0.45) : textLight.opacity(0.42)
    case .done:
      return isDark ? mintDark : mintLight
    case .blocked:
      return isDark ? coralDark : coralLight
    case .error:
      return isDark ? dangerDark : dangerLight
    }
  }

  static func primaryText(for scheme: ColorScheme) -> Color {
    scheme == .dark ? textDark : textLight
  }

  static func subtitleText(for scheme: ColorScheme) -> Color {
    scheme == .dark ? subtitleDark : subtitleLight
  }
}

/// Vector `>_` brand mark matching `TunnBrandMark` (`#161616` rounded plate,
/// `rx 12/64`, stroke `5/64`).
private struct TunnGlyphView: View {
  let size: CGFloat
  let tint: Color

  var body: some View {
    ZStack {
      RoundedRectangle(cornerRadius: size * (12.0 / 64.0), style: .continuous)
        .fill(TunnLivePalette.brandPlate)
      TunnPromptGlyphShape()
        .stroke(
          tint,
          style: StrokeStyle(
            lineWidth: max(1.4, size * (5.0 / 64.0)),
            lineCap: .round,
            lineJoin: .round
          )
        )
    }
    .frame(width: size, height: size)
  }
}

private struct TunnPromptGlyphShape: Shape {
  func path(in rect: CGRect) -> Path {
    let w = rect.width
    let h = rect.height
    var path = Path()
    path.move(to: CGPoint(x: w * (16.0 / 64.0), y: h * (22.0 / 64.0)))
    path.addLine(to: CGPoint(x: w * (28.0 / 64.0), y: h * (32.0 / 64.0)))
    path.addLine(to: CGPoint(x: w * (16.0 / 64.0), y: h * (42.0 / 64.0)))

    path.move(to: CGPoint(x: w * (32.0 / 64.0), y: h * (44.0 / 64.0)))
    path.addLine(to: CGPoint(x: w * (48.0 / 64.0), y: h * (44.0 / 64.0)))
    return path
  }
}

private struct TunnLiveStatusPill: View {
  let label: String
  let urgency: TunnLiveActivityUrgency
  @Environment(\.colorScheme) private var colorScheme

  var body: some View {
    let color = TunnLivePalette.pillColor(for: urgency, scheme: colorScheme)
    HStack(spacing: 5) {
      Circle()
        .fill(color)
        .frame(width: 5.5, height: 5.5)
      Text(label)
        .font(.system(size: 11, weight: .semibold))
        .foregroundStyle(color)
        .lineLimit(1)
    }
    .padding(.horizontal, 8)
    .padding(.vertical, 2.5)
    .background(
      Capsule()
        .fill(color.opacity(0.14))
    )
    .overlay(
      Capsule()
        .strokeBorder(color.opacity(0.35), lineWidth: 1.0)
    )
  }
}

private struct TunnLockScreenView: View {
  let state: TunnAgentsAttributes.ContentState
  @Environment(\.colorScheme) private var colorScheme

  var body: some View {
    let display = state.display
    HStack(spacing: 12) {
      TunnGlyphView(
        size: 34,
        tint: TunnLivePalette.glyphTint(for: display.urgency)
      )
      VStack(alignment: .leading, spacing: 2) {
        Text(display.headline)
          .font(.system(size: 15, weight: .semibold))
          .monospacedDigit()
          .foregroundStyle(TunnLivePalette.primaryText(for: colorScheme))
          .lineLimit(1)
        Text(display.subtitle)
          .font(.system(size: 12, weight: .regular))
          .foregroundStyle(TunnLivePalette.subtitleText(for: colorScheme))
          .lineLimit(1)
      }
      Spacer(minLength: 6)
      if let pillLabel = display.pillLabel {
        TunnLiveStatusPill(label: pillLabel, urgency: display.urgency)
      } else {
        Circle()
          .fill(TunnLivePalette.dotColor(for: display.urgency, scheme: colorScheme))
          .frame(width: 8, height: 8)
          .accessibilityHidden(true)
      }
    }
    .padding(.horizontal, 16)
    .padding(.vertical, 14)
    .frame(minHeight: 64)
  }
}

struct TunnLiveActivityWidget: Widget {
  var body: some WidgetConfiguration {
    ActivityConfiguration(for: TunnAgentsAttributes.self) { context in
      TunnLockScreenView(state: context.state)
        .activityBackgroundTint(TunnLivePalette.adaptiveBackgroundTint)
        .activitySystemActionForegroundColor(TunnLivePalette.adaptiveActionForeground)
        .widgetURL(tunnInboxURL)
    } dynamicIsland: { context in
      let state = context.state
      let display = state.display
      let islandTint = TunnLivePalette.islandTint(for: display.urgency)
      let glyphTint = TunnLivePalette.glyphTint(for: display.urgency)

      return DynamicIsland {
        DynamicIslandExpandedRegion(.leading) {
          TunnGlyphView(size: 28, tint: glyphTint)
            .padding(.leading, 4)
        }
        DynamicIslandExpandedRegion(.trailing) {
          Text("tunn.sh")
            .font(.system(size: 11.5, weight: .medium, design: .monospaced))
            .foregroundStyle(TunnLivePalette.subtitleDark)
            .padding(.trailing, 4)
        }
        DynamicIslandExpandedRegion(.center) {
          VStack(alignment: .leading, spacing: 2) {
            Text(display.headline)
              .font(.system(size: 14.5, weight: .semibold))
              .monospacedDigit()
              .foregroundStyle(TunnLivePalette.textDark)
              .lineLimit(1)
            Text(display.subtitle)
              .font(.system(size: 11.5, weight: .regular))
              .foregroundStyle(TunnLivePalette.subtitleDark)
              .lineLimit(1)
          }
          .frame(maxWidth: .infinity, alignment: .leading)
        }
        DynamicIslandExpandedRegion(.bottom) {
          HStack(spacing: 8) {
            HStack(spacing: 8) {
              expandedMetric(
                label: "blocked",
                value: state.blocked,
                tint: state.blocked > 0 ? TunnLivePalette.coralDark : TunnLivePalette.subtitleDark
              )
              expandedMetric(
                label: "error",
                value: state.error,
                tint: state.error > 0 ? TunnLivePalette.dangerDark : TunnLivePalette.subtitleDark
              )
              expandedMetric(
                label: "done",
                value: state.done,
                tint: state.done > 0 ? TunnLivePalette.mintDark : TunnLivePalette.subtitleDark
              )
              expandedMetric(
                label: "working",
                value: state.working,
                tint: state.working > 0 ? TunnLivePalette.textDark : TunnLivePalette.subtitleDark
              )
            }
            .minimumScaleFactor(0.8)
            Spacer(minLength: 6)
            Text("Inbox ›")
              .font(.system(size: 11.5, weight: .semibold))
              .foregroundStyle(islandTint)
              .padding(.horizontal, 10)
              .padding(.vertical, 4)
              .background(Capsule().fill(islandTint.opacity(0.16)))
          }
          .padding(.horizontal, 4)
          .padding(.top, 2)
        }
      } compactLeading: {
        TunnGlyphView(size: 20, tint: glyphTint)
      } compactTrailing: {
        HStack(spacing: 4) {
          if display.urgency != .done {
            Circle()
              .fill(display.urgency == .working ? TunnLivePalette.textDark.opacity(0.65) : islandTint)
              .frame(width: 5, height: 5)
          }
          Text(display.compactText)
            .font(.system(size: 12.5, weight: .semibold))
            .monospacedDigit()
            .foregroundStyle(islandTint)
            .lineLimit(1)
        }
      } minimal: {
        Text(display.minimalText)
          .font(.system(size: 12, weight: .semibold))
          .monospacedDigit()
          .foregroundStyle(islandTint)
          .lineLimit(1)
      }
      .widgetURL(tunnInboxURL)
      .keylineTint(islandTint)
    }
  }

  @ViewBuilder
  private func expandedMetric(label: String, value: Int, tint: Color) -> some View {
    HStack(spacing: 3) {
      Text("\(value)")
        .font(.system(size: 12, weight: .semibold))
        .monospacedDigit()
        .foregroundStyle(tint)
      Text(label)
        .font(.system(size: 11, weight: .regular))
        .foregroundStyle(TunnLivePalette.subtitleDark)
    }
    .lineLimit(1)
  }
}
