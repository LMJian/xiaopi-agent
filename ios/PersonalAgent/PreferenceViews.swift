import Foundation
import Identity
import SwiftUI

private struct SuggestionItem: Decodable, Identifiable {
    let messageId: UUID
    let conversationId: UUID
    let candidateId: UUID?
    let fallbackText: String
    let createdAt: Date
    var id: UUID { messageId }
}
private struct SuggestionPage: Decodable {
    let items: [SuggestionItem]
    let nextCursor: String?
}

struct SuggestionsHome: View {
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    @State private var items: [SuggestionItem] = []
    @State private var cursor: String?
    @State private var loading = false
    @State private var error: String?
    @State private var feedback: String?
    @Environment(\.scenePhase) private var scene

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 18) {
                PageHeading(title: "为你想一步", subtitle: "来自你授权的任务与已确认偏好。")
                NavigationLink { TopicPanel(identity: identity) } label: {
                    AppCard { FeatureLabel(title: "任务回顾设置", subtitle: "授权范围、频率与静默时段", symbol: "slider.horizontal.3") }
                }.buttonStyle(.plain)
                if loading && items.isEmpty { ProgressView().frame(maxWidth: .infinity).padding() }
                if items.isEmpty && !loading {
                    AppEmptyState(title: "有合适的建议时，我会告诉你", explanation: "可以先开启任务回顾。已发布的结果会留在这里，也能在对应对话中查看。", symbol: "sparkles")
                }
                ForEach(items) { item in
                    AppCard {
                        Label("任务回顾", systemImage: "sparkles").font(.caption).foregroundStyle(.secondary)
                        MessageText(text: item.fallbackText)
                        Text(item.createdAt, style: .date).font(.caption).foregroundStyle(.secondary)
                        Divider()
                        HStack {
                            NavigationLink("打开相关对话") {
                                NotificationConversation(store: chat, identity: identity,
                                    target: MessageLocator(conversation: item.conversationId, message: item.id))
                            }
                            Spacer()
                            if item.candidateId != nil {
                                Menu("反馈") {
                                    Button("有用") { Task { await sendFeedback(item, kind: "useful") } }
                                    Button("无用") { Task { await sendFeedback(item, kind: "not_useful") } }
                                    Button("太频繁") { Task { await sendFeedback(item, kind: "too_frequent") } }
                                    Button("停止任务回顾", role: .destructive) { Task { await sendFeedback(item, kind: "stop_topic") } }
                                }
                            }
                        }.font(.subheadline)
                    }
                }
                if cursor != nil { Button("加载更多建议") { Task { await load(more: true) } } }
                if let feedback { InlineNotice(text: feedback, symbol: "checkmark.circle") }
                if let error { InlineNotice(text: error) }
            }
            .padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("建议").navigationBarTitleDisplayMode(.inline)
        .scrollBounceBehavior(.always)
        .toolbar {
            Button { Task { await load() } } label: { Image(systemName: "arrow.clockwise") }
                .accessibilityLabel("刷新建议").disabled(loading)
        }
        .task(id: scene) { if scene == .active { await load() } }
        .refreshable { await load() }
    }

    private func load(more: Bool = false) async {
        guard !loading, !more || cursor != nil else { return }
        loading = true
        defer { loading = false }
        do {
            let data = try await identity.productRequest("GET", "v1/suggestions" + (more ? cursor.map { "?cursor=" + $0 } ?? "" : ""))
            let decoder = JSONDecoder()
            decoder.keyDecodingStrategy = .convertFromSnakeCase
            decoder.dateDecodingStrategy = .custom { decoder in
                let string = try decoder.singleValueContainer().decode(String.self)
                let format = ISO8601DateFormatter()
                format.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
                if let date = format.date(from: string) { return date }
                format.formatOptions = [.withInternetDateTime]
                guard let date = format.date(from: string) else { throw IdentityError.response }
                return date
            }
            let page = try decoder.decode(SuggestionPage.self, from: data)
            if more {
                let known = Set(items.map(\.id))
                items.append(contentsOf: page.items.filter { !known.contains($0.id) })
            } else { items = page.items }
            cursor = page.nextCursor
            error = nil
        } catch { self.error = productErrorText(error) }
    }

    private func sendFeedback(_ item: SuggestionItem, kind: String) async {
        guard let candidate = item.candidateId else { return }
        do {
            let key = UUID()
            _ = try await identity.productRequest("POST", "v1/proactive-topics/task-review/feedback", payload: productBody([
                "message_id":item.id.uuidString.lowercased(),"candidate_id":candidate.uuidString.lowercased(),
                "feedback":kind,"idempotency_key":key.uuidString.lowercased()
            ]), requestID: key)
            feedback = kind == "stop_topic" ? "任务回顾已停止。" : "反馈已记录。"
            error = nil
        } catch { self.error = productErrorText(error) }
    }
}

private struct GrantScope: Decodable {
    let action: String
    let dataScopes: [String]
}
private struct GrantItem: Decodable, Identifiable {
    let grantId: UUID
    let version: Int64
    let scope: GrantScope
    var id: UUID { grantId }
}
private struct GrantPage: Decodable { let items: [GrantItem] }

struct GrantsPanel: View {
    let identity: IdentityStore
    @State private var items: [GrantItem] = []
    @State private var error: String?
    @State private var revoke: GrantItem?
    @State private var busy = false

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 18) {
                PageHeading(title: "你允许小皮读取什么", subtitle: "范围清楚，也可以随时撤回。")
                ForEach(items) { item in
                    AppCard {
                        Text("任务回顾只读授权").font(.headline)
                        ForEach(item.scope.dataScopes, id: \.self) { scope in
                            Label(scope == "tasks.completed" ? "已完成的任务" : scope == "memories.user_explicit" ? "已确认的记忆" : scope, systemImage: "checkmark")
                                .font(.subheadline)
                        }
                        Button("撤回这项授权", role: .destructive) { revoke = item }
                    }
                }
                if items.isEmpty && !busy && error == nil {
                    AppEmptyState(title: "当前没有启用的主动授权", explanation: "在任务回顾设置中明确选择只读范围。", symbol: "hand.raised")
                }
                NavigationLink { TopicPanel(identity: identity) } label: {
                    AppCard { FeatureLabel(title: "任务回顾设置", subtitle: "调整范围与工作节奏", symbol: "sparkles") }
                }.buttonStyle(.plain)
                if let error { InlineNotice(text: error) }
            }
            .padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("隐私与授权").navigationBarTitleDisplayMode(.inline)
        .task { await load() }
        .refreshable { await load() }
        .disabled(busy)
        .confirmationDialog("撤回任务回顾授权？", isPresented: Binding(get: { revoke != nil }, set: { if !$0 { revoke = nil } })) {
            if let revoke { Button("确认撤回", role: .destructive) { Task { await remove(revoke) } } }
        } message: { Text("任务回顾将停止，旧候选会失效。你独立确认的提醒继续保留。") }
    }

    private func load() async {
        do {
            let data = try await identity.productRequest("GET", "v1/grants")
            items = try productDecode(GrantPage.self, from: data).items
            error = nil
        } catch { self.error = productErrorText(error) }
    }

    private func remove(_ grant: GrantItem) async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        do {
            let key = UUID()
            _ = try await identity.productRequest("DELETE", "v1/grants/" + grant.id.uuidString.lowercased(),
                payload: productBody(["expected_version":grant.version,"idempotency_key":key.uuidString.lowercased()]), requestID: key)
            await load()
        } catch { self.error = productErrorText(error) }
    }
}
