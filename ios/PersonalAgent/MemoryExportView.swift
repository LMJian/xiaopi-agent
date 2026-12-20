import Foundation
import Identity
import SwiftUI
import UIKit

struct MemoryExportView: View {
    let identity: IdentityStore
    let account: UUID
    let memoryIDs: [UUID]
    @State private var confirmed = false
    @State private var loading = false
    @State private var preview: String?
    @State private var shareItem: MemoryExportShareItem?
    @State private var error: String?
    @State private var generation = UUID()
    @Environment(\.scenePhase) private var scene

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                PageHeading(title: "导出已确认记忆", subtitle: memoryIDs.isEmpty ? "全部当前已确认内容" : "已选择 \(memoryIDs.count) 条")
                Text("生成导出时的 Markdown 副本，最多100条、256KiB。记忆内容可能包含个人信息，之后的更改或撤销不会同步到已有副本。")
                    .font(.subheadline).foregroundStyle(AppStyle.secondaryText)
                Toggle("确认生成这些已确认记忆的副本", isOn: $confirmed).accessibilityIdentifier("export.confirm")
                Button("生成预览") { Task { await download() } }.disabled(!confirmed || loading)
                    .accessibilityIdentifier("export.generate")
                if loading { ProgressView() }
                if let preview {
                    Text("文件预览").font(.headline)
                    Text(verbatim: preview).font(.system(.body, design: .monospaced)).textSelection(.enabled)
                        .accessibilityIdentifier("export.preview")
                    Button("打开系统分享面板") { share() }.accessibilityIdentifier("export.share")
                    Text("分享结束或取消后会清除本机临时副本。副本24小时后不可分享，回到前台时清理。")
                        .font(.caption).foregroundStyle(AppStyle.secondaryText)
                }
                if let error { InlineNotice(text: error) }
            }.padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("记忆导出").navigationBarTitleDisplayMode(.inline)
        .sheet(item: $shareItem, onDismiss: clear) { item in
            MemoryExportShare(url: item.url) { shareItem = nil; clear() }
        }
        .onChange(of: scene) { _, phase in
            generation = UUID()
            loading = false
            if phase == .active {
                do { try MemoryExportFiles.shared.removeExpired(account: account, server: identity.address) }
                catch { clear(); self.error = "临时副本已过期，请重新生成。" }
            }
        }
        .onDisappear { clear() }
    }
    private func clear() {
        generation = UUID()
        preview = nil
        shareItem = nil
        try? MemoryExportFiles.shared.purgeAll()
    }
    private func download() async {
        clear()
        let request = UUID()
        generation = request
        loading = true
        error = nil
        defer { if generation == request { loading = false } }
        do {
            let data = try await identity.productRequest("POST", "v1/memories/export", payload: productBody([
                "memory_ids": memoryIDs.map { $0.uuidString.lowercased() }
            ]))
            guard generation == request, scene == .active,
                  let current = try identity.cachedDeviceForLocalRules(), current.userID == account,
                  let text = String(data: data, encoding: .utf8) else { return }
            _ = try MemoryExportFiles.shared.save(data, account: account, server: identity.address)
            preview = text
        } catch {
            guard generation == request, identity.snapshot?.userID == account else { return }
            clear()
            switch (error as? IdentityError)?.status {
            case 404: self.error = "所选记忆或权限已变化，请返回刷新后重新选择。"
            case 413: self.error = "内容超过100条或256KiB，请减少选择后重试。"
            default: self.error = productErrorText(error)
            }
            loading = false
        }
    }
    private func share() {
        do {
            guard let current = try identity.cachedDeviceForLocalRules(), current.userID == account else { clear(); return }
            let url = try MemoryExportFiles.shared.shareable(account: account, server: identity.address)
            shareItem = MemoryExportShareItem(url: url)
        } catch {
            clear()
            self.error = "临时副本已过期或身份已变化，请重新生成。"
        }
    }
}
private struct MemoryExportShareItem: Identifiable {
    let id = UUID()
    let url: URL
}
private struct MemoryExportShare: UIViewControllerRepresentable {
    let url: URL
    let complete: () -> Void
    func makeUIViewController(context: Context) -> UIActivityViewController {
        let controller = UIActivityViewController(activityItems: [url], applicationActivities: nil)
        controller.completionWithItemsHandler = { _, _, _, _ in complete() }
        return controller
    }
    func updateUIViewController(_ uiViewController: UIActivityViewController, context: Context) {}
}
