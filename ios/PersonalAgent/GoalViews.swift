import Foundation
import Identity
import SwiftUI

private struct WeeklyGoalWindow: Decodable, Identifiable {
    let weekNo: Int
    let startsAtMs: Int64
    let endsAtMs: Int64
    let dueAtMs: Int64
    let deadlineMs: Int64
    let state: String
    let reason: String?
    let resultMessageId: UUID?
    var id: Int { weekNo }
    var status: String {
        ["scheduled": "等待本期检查", "running": "正在检查", "prepared": "总结待发布", "reported": "总结已发布",
         "silent": "本期无更新", "failed": "本期检查失败", "skipped": "本期已跳过"][state] ?? "状态待确认"
    }
}
private struct WeeklyGoal: Decodable, Identifiable {
    let goalId: UUID
    let kind: String
    let state: String
    let version: Int64
    let timeZone: String
    let conversationId: UUID
    let closedWeeks: Int
    let reportedWeeks: Int
    let windows: [WeeklyGoalWindow]?
    var id: UUID { goalId }
    var status: String { ["active": "跟进中", "paused": "已暂停", "completed": "四周已结束", "canceled": "已取消授权"][state] ?? "状态待确认" }
}
private struct WeeklyGoalPage: Decodable { let items: [WeeklyGoal]; let nextCursor: String? }

struct GoalsHome: View {
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    let account: UUID
    @State private var items: [WeeklyGoal] = []
    @State private var cursor: String?
    @State private var listState: ListLoadState = .idle
    @State private var creating = false
    @State private var generation = UUID()
    @Environment(\.scenePhase) private var scene

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 16) {
                PageHeading(title: "长期目标", subtitle: "连续四周，回顾已有明确结果的任务。")
                Button("创建四周回顾") { creating = true }
                    .disabled(listState.isLoading || items.contains { $0.state == "active" || $0.state == "paused" })
                ForEach(items) { goal in
                    NavigationLink {
                        GoalDetail(identity: identity, chat: chat, account: account, goal: goal)
                    } label: {
                        AppCard {
                            Text("连续四周做周回顾").font(.headline)
                            Text(goal.status).foregroundStyle(.secondary)
                            Text("已结束 \(goal.closedWeeks)/4 期 · 已发布 \(goal.reportedWeeks) 份总结").font(.subheadline)
                        }
                    }.buttonStyle(.plain)
                }
                if cursor != nil && !listState.hasPageRetry { Button("加载更多目标") { Task { await load(more: true) } }.disabled(listState.isLoading) }
                ListLoadFeedback(state: listState, isEmpty: items.isEmpty, retry: { more in Task { await load(more: more) } }) {
                    Text("创建后可查看四个周期，以及无更新、跳过或失败的原因。").foregroundStyle(.secondary)
                }
            }.padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("长期目标").navigationBarTitleDisplayMode(.inline)
        .sheet(isPresented: $creating, onDismiss: { Task { await load() } }) {
            GoalCreation(identity: identity, account: account)
        }
        .task(id: scene) { if scene == .active { await load() } }
        .onChange(of: scene) { _, phase in
            if phase != .active {
                generation = UUID()
                if listState.isLoading { listState = items.isEmpty ? .idle : .loaded }
            }
        }
        .refreshable { await load() }
    }
    private func load(more: Bool = false) async {
        guard !more || cursor != nil else { return }
        let request = UUID()
        generation = request
        let previous: ListLoadState = listState.isLoading ? (items.isEmpty ? .idle : .loaded) : listState
        listState = .loading
        do {
            let suffix = more ? cursor.map { "?cursor=" + $0 } ?? "" : ""
            let data = try await identity.productRequest("GET", "v1/goals" + suffix)
            let page = try productDecode(WeeklyGoalPage.self, from: data)
            try Task.checkCancellation()
            guard generation == request, identity.snapshot?.userID == account, scene == .active else { return }
            items = more ? items + page.items.filter { item in !items.contains { $0.id == item.id } } : page.items
            cursor = page.nextCursor
            listState = .loaded
        } catch {
            guard generation == request, identity.snapshot?.userID == account else { return }
            listState = Task.isCancelled ? previous : .failed(productErrorText(error), more: more)
        }
    }
}

private struct GoalCreation: View {
    let identity: IdentityStore
    let account: UUID
    @State private var zone = TimeZone.current.identifier
    @State private var authorized = false
    @State private var saving = false
    @State private var error: String?
    @State private var key = UUID()
    @Environment(\.dismiss) private var dismiss
    private var dates: (Date, Date)? {
        guard let timezone = TimeZone(identifier: zone) else { return nil }
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = timezone
        let now = Date()
        let weekday = calendar.component(.weekday, from: now)
        let distance = (9 - weekday) % 7
        guard let start = calendar.date(byAdding: .day, value: distance == 0 ? 7 : distance, to: calendar.startOfDay(for: now)),
              let end = calendar.date(byAdding: .day, value: 7, to: start),
              let due = calendar.date(bySettingHour: 9, minute: 0, second: 0, of: end) else { return nil }
        return (start, due)
    }
    var body: some View {
        NavigationStack {
            Form {
                Section("计划范围") {
                    Text("连续四周做周回顾")
                    Text("每周只读回顾已完成且有可见结果的日历任务和已结束的条件提醒。每期本地周一 09:00 检查，48小时内补做。")
                    Text("时区（IANA）")
                    TextField("例如 Asia/Shanghai", text: $zone).textInputAutocapitalization(.never).autocorrectionDisabled()
                        .accessibilityIdentifier("goal.zone")
                    if let dates, let timezone = TimeZone(identifier: zone) {
                        Text("第一期开始 \(dates.0.formatted(Date.FormatStyle(date: .abbreviated, time: .shortened, timeZone: timezone)))")
                        Text("首次检查 \(dates.1.formatted(Date.FormatStyle(date: .abbreviated, time: .shortened, timeZone: timezone)))")
                    }
                    Text("以上为当前时区预览，受理后的四个固定周期以目标详情为准。").font(.caption).foregroundStyle(.secondary)
                    Toggle("授权读取这些已完成任务并生成回顾", isOn: $authorized).accessibilityIdentifier("goal.authorize")
                }
                Section {
                    Button("确认创建四周回顾") { Task { await create() } }
                        .disabled(!authorized || dates == nil || saving)
                    if let error { Text(error).foregroundStyle(.red) }
                }
            }
            .navigationTitle("创建四周回顾")
            .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() } } }
            .onChange(of: zone) { _, _ in key = UUID() }
        }
    }
    private func create() async {
        saving = true
        defer { saving = false }
        do {
            _ = try await identity.productRequest("POST", "v1/goals", payload: productBody([
                "kind": "weekly_review", "time_zone": zone, "idempotency_key": key.uuidString.lowercased()
            ]))
            guard identity.snapshot?.userID == account else { return }
            dismiss()
        } catch {
            guard identity.snapshot?.userID == account else { return }
            self.error = (error as? IdentityError)?.status == 409 ? "目标未创建。可能已有跟进中的目标，或服务尚未开放创建，请关闭后刷新。" : productErrorText(error)
        }
    }
}

private struct GoalDetail: View {
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    let account: UUID
    @State var goal: WeeklyGoal
    @State private var error: String?
    @State private var command: String?
    @State private var saving = false
    @State private var generation = UUID()
    @Environment(\.scenePhase) private var scene
    private func date(_ value: Int64) -> String {
        Date(timeIntervalSince1970: Double(value) / 1000).formatted(Date.FormatStyle(date: .abbreviated, time: .shortened, timeZone: TimeZone(identifier: goal.timeZone) ?? .gmt))
    }
    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 16) {
                PageHeading(title: "连续四周做周回顾", subtitle: goal.status)
                Text("已结束 \(goal.closedWeeks)/4 期 · 已发布 \(goal.reportedWeeks) 份总结")
                Text("时区 \(goal.timeZone)").font(.subheadline).foregroundStyle(.secondary)
                ForEach(goal.windows ?? []) { window in
                    AppCard {
                        Text("第 \(window.weekNo) 期 · \(window.status)").font(.headline)
                        Text("\(date(window.startsAtMs)) 至 \(date(window.endsAtMs))").font(.subheadline)
                        Text("检查 \(date(window.dueAtMs))\n补做截止 \(date(window.deadlineMs))").font(.caption).foregroundStyle(.secondary)
                        if let reason = window.reason { Text(reasonText(reason)).font(.caption).foregroundStyle(.secondary) }
                        if let message = window.resultMessageId {
                            NavigationLink("查看本期总结") {
                                SourceMessageView(identity: identity, chat: chat, account: account, conversation: goal.conversationId, message: message)
                            }
                        }
                    }
                }
                if goal.state == "active" { Button("暂停目标") { command = "pause" }.disabled(saving) }
                if goal.state == "paused" { Button("恢复目标") { command = "resume" }.disabled(saving) }
                if goal.state == "active" || goal.state == "paused" {
                    Button("取消并撤销授权", role: .destructive) { command = "cancel" }.disabled(saving)
                }
                if let error { InlineNotice(text: error) }
            }.padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("目标详情").navigationBarTitleDisplayMode(.inline)
        .task(id: scene) { if scene == .active { await load() } }
        .onChange(of: scene) { _, phase in if phase != .active { generation = UUID() } }
        .refreshable { await load() }
        .confirmationDialog("确认更改目标？", isPresented: Binding(get: { command != nil }, set: { if !$0 { command = nil } })) {
            if let command { Button(command == "cancel" ? "确认撤销授权" : "确认更改", role: command == "cancel" ? .destructive : nil) { Task { await update(command) } } }
        } message: { Text("暂停会终止在途检查并跳过已到期周期。恢复从之后符合条件的周期继续。取消会结束全部剩余周期。") }
    }
    private func reasonText(_ reason: String) -> String {
        ["no_updates": "本期没有符合范围的新结果。", "window_deadline": "已超过48小时补做期限。", "run_deadline": "本次检查超过固定处理期限。", "source_changed": "来源或执行事实已变化，本期未发布。", "authorization_changed": "本期授权已暂停或撤销。", "job_exhausted": "本次处理已结束，请查看后续周期。"][reason] ?? "本期状态已记录。"
    }
    private func load() async {
        let request = UUID()
        generation = request
        do {
            let data = try await identity.productRequest("GET", "v1/goals/" + goal.id.uuidString.lowercased())
            let fresh = try productDecode(WeeklyGoal.self, from: data)
            guard generation == request, identity.snapshot?.userID == account, scene == .active, fresh.version >= goal.version else { return }
            goal = fresh
            error = nil
        } catch {
            guard generation == request, identity.snapshot?.userID == account else { return }
            self.error = productErrorText(error)
        }
    }
    private func update(_ action: String) async {
        command = nil
        generation = UUID()
        saving = true
        defer { saving = false }
        do {
            let data = try await identity.productRequest("PATCH", "v1/goals/" + goal.id.uuidString.lowercased(), payload: productBody([
                "expected_version": goal.version, "command": action, "idempotency_key": UUID().uuidString.lowercased()
            ]))
            let fresh = try productDecode(WeeklyGoal.self, from: data)
            guard identity.snapshot?.userID == account else { return }
            goal = fresh
            error = nil
        } catch {
            guard identity.snapshot?.userID == account else { return }
            if (error as? IdentityError)?.status == 409 {
                await load()
                self.error = "目标状态已变化，已刷新。请核对后重新选择操作。"
            } else { self.error = productErrorText(error) }
        }
    }
}
