import Identity
import SwiftUI

private struct ActivityItem: Decodable, Identifiable {
    let runId: UUID
    let conversationId: UUID
    let taskId: UUID?
    let messageId: UUID?
    let operationId: UUID?
    let kind: String
    let state: String
    let createdAtMs: Int64
    var id: UUID { runId }

    var title: String {
        switch kind {
        case "digest-v1": "整理对话"
        case "weekly-review-v1": "目标回顾"
        case "proactive-v1": "任务回顾"
        case "event-v1": "提醒"
        case "calendar.create": "写入日历"
        case "task.create": "创建提醒"
        default: "对话回复"
        }
    }

    var status: String {
        switch state {
        case "waiting_approval": "等你确认"
        case "waiting_device", "waiting_result": "等待原设备"
        case "unknown": "结果待核对"
        case "failed": "未完成"
        case "expired": "确认已过期"
        case "published": "消息已发布"
        case "displayed": "手机已展示"
        case "calendar_saved": "已写入日历"
        case "succeeded": "已结束"
        case "canceled": "已取消"
        case "retry_wait": "等待重试"
        case "queued": "已受理"
        default: "正在处理"
        }
    }
}

private struct ActivityPage: Decodable {
    let items: [ActivityItem]
    let nextCursor: String?
}

struct ActivityView: View {
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    @ObservedObject var inbox: CalendarInbox
    let account: UUID
    let didChange: () -> Void
    @State private var items: [ActivityItem] = []
    @State private var cursor: String?
    @State private var state: ListLoadState = .idle
    @State private var generation = UUID()
    @State private var action: ActivityItem?
    @Environment(\.scenePhase) private var scene

    private enum Grouping: String, CaseIterable {
        case attention = "需要你处理", active = "进行中", finished = "已结束"
    }

    private func localRecord(_ item: ActivityItem) -> CalendarRecord? {
        guard let operation = item.operationId else { return nil }
        return inbox.records.first {
            $0.command.operationId == operation && $0.command.originDeviceId == identity.snapshot?.deviceID
        }
    }

    private func group(_ item: ActivityItem) -> Grouping {
        if let record = localRecord(item), record.canRetryUpload || record.change == .pending { return .attention }
        switch item.state {
        case "waiting_approval", "waiting_device", "waiting_result", "unknown": return .attention
        case "queued", "running", "retry_wait": return .active
        default: return .finished
        }
    }

    var body: some View {
        List {
            ForEach(Grouping.allCases, id: \.self) { category in
                let rows = items.filter { group($0) == category }
                if !rows.isEmpty {
                    Section(category.rawValue) {
                        ForEach(rows) { item in
                            row(item).accessibilityIdentifier("activity." + item.kind)
                        }
                    }
                }
            }
            if cursor != nil && !state.hasPageRetry {
                Button("加载更多动态") { Task { await load(more: true) } }.disabled(state.isLoading)
            }
            ListLoadFeedback(state: state, isEmpty: items.isEmpty, retry: { more in Task { await load(more: more) } }) {
                AppEmptyState(title: "还没有执行记录", explanation: "小皮的回复、提醒和整理进度会显示在这里。", symbol: "clock")
            }
        }
        .navigationTitle("执行动态")
        .navigationBarTitleDisplayMode(.inline)
        .refreshable { await load() }
        .task(id: scene) {
            if scene == .active { await load() }
            else { generation = UUID(); items = []; cursor = nil; state = .idle }
        }
        .onReceive(NotificationCenter.default.publisher(for: .xiaopiSourcesChanged)) { note in
            guard let change = note.object as? SourceInvalidation, change.account == account else { return }
            generation = UUID()
            items.removeAll { $0.conversationId == change.conversation }
            cursor = nil
            state = .idle
            if scene == .active { Task { await load() } }
        }
        .sheet(item: $action, onDismiss: { Task { await load() } }) { item in
            ActionCenter(chat: chat, didChangeTasks: didChange, operationFilter: item.operationId,
                         findApproval: item.state == "waiting_approval")
        }
    }

    @ViewBuilder private func row(_ item: ActivityItem) -> some View {
        if item.operationId != nil, group(item) == .attention {
            Button { action = item } label: { summary(item) }
        } else if let id = item.taskId, item.kind != "proactive-v1" {
            NavigationLink {
                ActivityTask(id: id, identity: identity, chat: chat, account: account, didChange: didChange)
            } label: { summary(item) }
        } else {
            NavigationLink {
                ChatDetail(store: chat, identity: identity, conversation: item.conversationId,
                           locator: item.messageId.map { MessageLocator(conversation: item.conversationId, message: $0) })
            } label: { summary(item) }
        }
    }

    private func summary(_ item: ActivityItem) -> some View {
        VStack(alignment: .leading, spacing: 5) {
            Text(item.title).font(.headline)
            Text(item.state == "unknown" ? item.status : (localRecord(item)?.statusText ?? item.status)).font(.subheadline)
            Text(Date(timeIntervalSince1970: Double(item.createdAtMs) / 1000), format: .dateTime.month().day().hour().minute())
                .font(.caption).foregroundStyle(.secondary)
        }
        .padding(.vertical, 4)
    }

    private func load(more: Bool = false) async {
        guard !more || (cursor != nil && !state.isLoading) else { return }
        let request = UUID()
        generation = request
        state = .loading
        do {
            let suffix = more ? cursor.map { "?cursor=" + $0 } ?? "" : ""
            let data = try await identity.productRequest("GET", "v1/activities" + suffix)
            let page = try productDecode(ActivityPage.self, from: data)
            guard generation == request, identity.snapshot?.userID == account else { return }
            if more {
                let known = Set(items.map(\.id))
                items.append(contentsOf: page.items.filter { !known.contains($0.id) })
            } else { items = page.items }
            cursor = page.nextCursor
            state = .loaded
        } catch {
            guard generation == request else { return }
            state = .failed(productErrorText(error), more: more)
        }
    }
}

private struct ActivityTask: View {
    let id: UUID
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    let account: UUID
    let didChange: () -> Void
    @State private var task: ProductTask?
    @State private var error: String?

    var body: some View {
        Group {
            if let task {
                TaskDetail(task: task, identity: identity, chat: chat, account: account, didChange: didChange)
            } else if let error {
                InlineNotice(text: error)
            } else { ProgressView("正在打开任务") }
        }
        .task {
            do {
                let data = try await identity.productRequest("GET", "v1/tasks/" + id.uuidString.lowercased())
                guard identity.snapshot?.userID == account else { return }
                task = try productDecode(ProductTask.self, from: data)
            } catch { self.error = productErrorText(error) }
        }
    }
}
