import Identity
import SwiftUI

// Shared presentation uses semantic colors so system appearance and contrast settings apply.
enum AppStyle {
    static let background = Color(uiColor: .systemGroupedBackground)
    static let surface = Color(uiColor: .secondarySystemGroupedBackground)
    static let accent = Color.accentColor
    static let actionFill = Color(uiColor: UIColor { traits in
        if traits.accessibilityContrast == .high { return UIColor.label.resolvedColor(with: traits) }
        return traits.userInterfaceStyle == .dark
            ? UIColor(red: 117/255, green: 183/255, blue: 1, alpha: 1)
            : UIColor(red: 0, green: 91/255, blue: 190/255, alpha: 1)
    })
    static let secondaryText = Color(uiColor: UIColor { traits in
        if traits.accessibilityContrast == .high { return UIColor.label.resolvedColor(with: traits) }
        return UIColor(white: traits.userInterfaceStyle == .dark ? 0.72 : 0.36, alpha: 1)
    })
    static let radius: CGFloat = 22
}

// SwiftUI's .keyboard toolbar can produce an invalid frame while iOS 27
// measures the input accessory. Keep Done in the app's bottom safe area.
struct KeyboardDoneBar: View {
    let dismiss: () -> Void

    var body: some View {
        Button(action: dismiss) {
            Text("完成")
                .font(.body.weight(.semibold))
                .frame(minWidth: 44, minHeight: 44)
                .contentShape(Rectangle())
        }
        .padding(.horizontal, 16)
        .frame(maxWidth: .infinity, alignment: .trailing)
        .background(.bar)
    }
}

struct PageHeading: View {
    let title: String
    let subtitle: String

    var body: some View {
        VStack(alignment: .leading, spacing: 7) {
            Text(title).font(.largeTitle.bold()).accessibilityAddTraits(.isHeader)
            Text(subtitle).font(.subheadline).foregroundStyle(AppStyle.secondaryText)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

struct AppCard<Content: View>: View {
    @ViewBuilder let content: Content

    var body: some View {
        VStack(alignment: .leading, spacing: 12) { content }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(18)
            .background(AppStyle.surface, in: RoundedRectangle(cornerRadius: AppStyle.radius))
    }
}

struct CardActions<Content: View>: View {
    @ViewBuilder let content: Content

    var body: some View {
        ViewThatFits(in: .horizontal) {
            HStack(spacing: 12) { content }.fixedSize(horizontal: true, vertical: false)
            VStack(alignment: .leading, spacing: 12) { content }
        }
        .buttonStyle(.bordered)
        .controlSize(.large)
    }
}

struct FeatureLabel: View {
    let title: String
    let subtitle: String
    let symbol: String

    var body: some View {
        HStack(spacing: 13) {
            Image(systemName: symbol)
                .font(.title3)
                .foregroundStyle(AppStyle.accent)
                .frame(minWidth: 36, minHeight: 40)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 3) {
                Text(title).font(.body.weight(.medium)).foregroundStyle(.primary)
                Text(subtitle).font(.caption).foregroundStyle(AppStyle.secondaryText)
            }
            Spacer(minLength: 4)
        }
        .padding(.vertical, 5)
        .accessibilityElement(children: .combine)
        .accessibilityLabel(title)
        .accessibilityHint(subtitle)
    }
}

struct StatusPill: View {
    let text: String
    var symbol = "clock"
    var tint: Color = .secondary

    var body: some View {
        Label {
            Text(text).foregroundStyle(.primary)
        } icon: {
            Image(systemName: symbol).foregroundStyle(tint).accessibilityHidden(true)
        }
            .font(.caption.weight(.medium))
            .padding(.horizontal, 10)
            .padding(.vertical, 6)
            .background(tint.opacity(0.1), in: Capsule())
            .fixedSize(horizontal: false, vertical: true)
    }
}

struct AppEmptyState: View {
    let title: String
    let explanation: String
    let symbol: String

    var body: some View {
        VStack(spacing: 13) {
            Image(systemName: symbol)
                .font(.system(size: 36, weight: .light))
                .foregroundStyle(.secondary)
                .accessibilityHidden(true)
            Text(title).font(.headline)
            Text(explanation)
                .font(.subheadline)
                .foregroundStyle(AppStyle.secondaryText)
                .multilineTextAlignment(.center)
        }
        .frame(maxWidth: .infinity)
        .padding(.vertical, 35)
    }
}

struct InlineNotice: View {
    let text: String
    var symbol = "info.circle"

    var body: some View {
        Label(text, systemImage: symbol)
            .font(.subheadline)
            .foregroundStyle(AppStyle.secondaryText)
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(14)
            .background(AppStyle.surface, in: RoundedRectangle(cornerRadius: 16))
            .accessibilityElement(children: .combine)
    }
}

enum ListLoadState {
    case idle, loading, loaded, failed(String, more: Bool)

    var isLoading: Bool {
        if case .loading = self { return true }
        return false
    }

    var hasPageRetry: Bool {
        if case .failed(_, more: true) = self { return true }
        return false
    }
}

struct ListLoadFeedback<EmptyContent: View>: View {
    let state: ListLoadState
    let isEmpty: Bool
    let retry: (Bool) -> Void
    @ViewBuilder let empty: EmptyContent

    var body: some View {
        switch state {
        case .idle, .loading:
            if isEmpty { ProgressView("正在加载").frame(maxWidth: .infinity).padding() }
        case .loaded:
            if isEmpty { empty }
        case .failed(let message, let more):
            InlineNotice(text: message, symbol: "exclamationmark.circle")
            Button("重试") { retry(more) }.buttonStyle(.bordered)
        }
    }
}

struct MessageText: View {
    let text: String
    var sender: String? = nil

    @ViewBuilder
    var body: some View {
        if let sender {
            paragraphs.accessibilityElement(children: .contain).accessibilityLabel(Text(sender))
        } else {
            paragraphs
        }
    }

    private var paragraphs: some View {
        VStack(alignment: .leading, spacing: 8) {
            ForEach(Array(text.components(separatedBy: "```").enumerated()), id: \.offset) { index, section in
                if index.isMultiple(of: 2) {
                    messageLines(section)
                } else {
                    ScrollView(.horizontal) {
                        Text(verbatim: section.trimmingCharacters(in: .newlines))
                            .font(.system(.callout, design: .monospaced)).padding(12)
                    }
                    .background(Color.primary.opacity(0.04), in: RoundedRectangle(cornerRadius: 10))
                }
            }
        }
        .textSelection(.enabled)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func messageLines(_ text: String) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            ForEach(Array(text.components(separatedBy: "\n").enumerated()), id: \.offset) { _, line in
                if line.hasPrefix("### ") {
                    Text(LocalizedStringKey(String(line.dropFirst(4)))).font(.headline)
                } else if line.hasPrefix("## ") {
                    Text(LocalizedStringKey(String(line.dropFirst(3)))).font(.title3.bold())
                } else if line.hasPrefix("# ") {
                    Text(LocalizedStringKey(String(line.dropFirst(2)))).font(.title2.bold())
                } else if line.hasPrefix("- ") || line.hasPrefix("* ") {
                    HStack(alignment: .top, spacing: 9) {
                        Text("•").accessibilityHidden(true)
                        Text(LocalizedStringKey(String(line.dropFirst(2))))
                    }
                } else if line.isEmpty {
                    Color.clear.frame(height: 3).accessibilityHidden(true)
                } else {
                    Text(LocalizedStringKey(line))
                }
            }
        }
    }
}

func productErrorText(_ error: Error) -> String {
    if case let IdentityError.server(status, requestID) = error {
        let message: String
        switch status {
        case 401: message = "身份已失效，请重新同步或登录。"
        case 409: message = "内容或状态已经变化，请刷新后再确认。"
        case 404: message = "这项内容已不可用，请返回刷新。"
        default: message = "服务暂时无法完成操作（\(status)）。"
        }
        return requestID.map { message + " 请求 ID " + $0 } ?? message
    }
    return "暂时无法同步，请检查连接后重试。"
}
