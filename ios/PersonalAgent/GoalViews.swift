import Foundation
import Identity
import SwiftUI

private struct GoalProgress: Decodable {
    let title: String
    let weeklyTarget: Int
    let linkedTaskIds: [UUID]
}

private struct ProgressSource: Decodable, Identifiable {
    let entryId: UUID
    let source: String
    let occurredAtMs: Int64
    let taskId: UUID?
    let taskResultKind: String?
    var id: UUID { entryId }
    var label: String {
        if source == "manual" { return "手动记录" }
        switch taskResultKind {
        case "reminder_published": return "提醒已发布"
        case "calendar_succeeded": return "日历已写入"
        default: return "任务结果"
        }
    }
}

private struct WeeklyGoalWindow: Decodable, Identifiable {
    let weekNo: Int
    let startsAtMs: Int64
    let endsAtMs: Int64
    let dueAtMs: Int64
    let deadlineMs: Int64
    let state: String
    let reason: String?
    let resultMessageId: UUID?
    let progressCount: Int?
    let progressEntries: [ProgressSource]?
    let checkpointTarget: Int?
    var manualCount: Int { progressEntries?.filter { $0.source == "manual" }.count ?? 0 }
    var editable: Bool { state == "scheduled" && endsAtMs > Date.now.timeIntervalSince1970.milliseconds }
    var id: Int { weekNo }
    var status: String {
        ["scheduled": startsAtMs > Date.now.timeIntervalSince1970.milliseconds ? "尚未开始" : "等待本期检查", "running": "正在检查", "prepared": "总结待发布", "reported": "总结已发布",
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
    let progress: GoalProgress?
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
                PageHeading(title: "长期目标", subtitle: "用四周记录进展，回顾有明确结果的任务。")
                Button("创建四周回顾") { creating = true }
                    .disabled(listState.isLoading || items.contains { $0.state == "active" || $0.state == "paused" })
                ForEach(items) { goal in
                    NavigationLink {
                        GoalDetail(identity: identity, chat: chat, account: account, goal: goal)
                    } label: {
                        AppCard {
                            Text("连续四周做周回顾").font(.headline)
                            Text(goal.status).foregroundStyle(AppStyle.secondaryText)
                            Text("已结束 \(goal.closedWeeks)/4 期 · 已发布 \(goal.reportedWeeks) 份总结").font(.subheadline)
                        }
                    }.buttonStyle(.plain)
                }
                if cursor != nil && !listState.hasPageRetry { Button("加载更多目标") { Task { await load(more: true) } }.disabled(listState.isLoading) }
                ListLoadFeedback(state: listState, isEmpty: items.isEmpty, retry: { more in Task { await load(more: more) } }) {
                    Text("创建后可查看四个周期，以及无更新、跳过或失败的原因。").foregroundStyle(AppStyle.secondaryText)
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
    @State private var trackProgress = false
    @State private var title = ""
    @State private var weeklyTarget = 3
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
    private var validProgress: Bool {
        !trackProgress || (1...120).contains(title.trimmingCharacters(in: .whitespacesAndNewlines).count)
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
                    Text("以上为当前时区预览，受理后的四个固定周期以目标详情为准。").font(.caption).foregroundStyle(AppStyle.secondaryText)
                    Toggle("授权读取这些已完成任务并生成回顾", isOn: $authorized).accessibilityIdentifier("goal.authorize")
                }
                Section("目标进展") {
                    Toggle("记录每周进展", isOn: $trackProgress).accessibilityIdentifier("goal.trackProgress")
                    if trackProgress {
                        TextField("目标名称", text: $title).accessibilityIdentifier("goal.progressTitle")
                        Stepper("每周 \(weeklyTarget) 次", value: $weeklyTarget, in: 1...30)
                        Text("可手动记一次，也可关联任务的成功结果。记录从第一期开始。")
                            .font(.footnote).foregroundStyle(AppStyle.secondaryText)
                    }
                }
                Section {
                    Button("确认创建四周回顾") { Task { await create() } }
                        .disabled(!authorized || dates == nil || saving || !validProgress)
                    if let error { InlineNotice(text: error, symbol: "exclamationmark.circle") }
                }
            }
            .navigationTitle("创建四周回顾")
            .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() } } }
            .onChange(of: zone) { _, _ in key = UUID() }
            .onChange(of: trackProgress) { key = UUID() }
            .onChange(of: title) { key = UUID() }
            .onChange(of: weeklyTarget) { key = UUID() }
        }
    }
    private func create() async {
        saving = true
        defer { saving = false }
        do {
            var fields: [String: Any] = ["kind": "weekly_review", "time_zone": zone, "idempotency_key": key.uuidString.lowercased()]
            if trackProgress { fields["progress"] = ["title": title, "weekly_target": weeklyTarget] }
            _ = try await identity.productRequest("POST", "v1/goals", payload: productBody(fields), requestID: key)
            guard identity.snapshot?.userID == account else { return }
            dismiss()
        } catch {
            guard identity.snapshot?.userID == account else { return }
            self.error = (error as? IdentityError)?.status == 409 ? "目标未创建。可能已有跟进中的目标，或服务尚未开放创建，请关闭后刷新。" : productErrorText(error)
        }
    }
}

private struct CheckpointDraft: Identifiable {
    let id: Int
    let version: Int64
    let target: Int
}

private struct GoalDetail: View {
    let identity: IdentityStore
    @ObservedObject var chat: ConversationStore
    let account: UUID
    @State var goal: WeeklyGoal
    @State private var error: String?
    @State private var command: String?
    @State private var saving = false
    @State private var editLinks = false
    @State private var checkpoint: CheckpointDraft?
    @State private var checkpointTarget = 1
    @State private var checkpointKey = UUID()
    @State private var draft: GoalReminderDraft?
    @State private var reminderSaved = false
    @State private var sourceTask: ProductTask?
    @State private var recordAttempt: (key: UUID, at: Int64)?
    @State private var linkAttempt: (key: UUID, tasks: Set<UUID>)?
    @State private var generation = UUID()
    @Environment(\.scenePhase) private var scene
    private func date(_ value: Int64) -> String {
        Date(timeIntervalSince1970: Double(value) / 1000).formatted(Date.FormatStyle(date: .abbreviated, time: .shortened, timeZone: TimeZone(identifier: goal.timeZone) ?? .gmt))
    }
    private var currentWeek: WeeklyGoalWindow? {
        let now = Date.now.timeIntervalSince1970.milliseconds
        return goal.windows?.first { $0.startsAtMs <= now && now < $0.endsAtMs && $0.state == "scheduled" }
    }

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 16) {
                PageHeading(title: goal.progress?.title ?? "连续四周做周回顾", subtitle: goal.status)
                if let progress = goal.progress {
                    AppCard {
                        if let week = currentWeek {
                            let entries = week.progressEntries ?? []
                            let manual = week.manualCount
                            let reminders = entries.filter { $0.taskResultKind == "reminder_published" }.count
                            let calendar = entries.filter { $0.taskResultKind == "calendar_succeeded" }.count
                            if week.checkpointTarget != nil {
                                Text("本周进展共 \(week.progressCount ?? 0) 条").font(.headline)
                            } else {
                                Text("本周 \(week.progressCount ?? 0) / \(progress.weeklyTarget) 次").font(.headline)
                            }
                            Text("手动记录 \(manual) 次 · 提醒发布 \(reminders) 次 · 日历写入 \(calendar) 次")
                                .font(.subheadline)
                            if reminders > 0 {
                                Text("提醒发布会计入进展，不代表你已完成目标。")
                                    .font(.footnote).foregroundStyle(AppStyle.secondaryText)
                            }
                            if calendar > 0 || reminders > 0 {
                                Text(calendar > 0 ? "日历写入计入进展。检查点是否达标只看手动记录。" : "检查点是否达标只看手动记录。")
                                    .font(.footnote).foregroundStyle(AppStyle.secondaryText)
                            }
                            if manual < (week.checkpointTarget ?? progress.weeklyTarget), goal.state == "active",
                               let next = goal.windows?.first(where: { $0.weekNo == week.weekNo + 1 && $0.editable }) {
                                Button("调整下周检查点") { beginCheckpoint(next, progress) }
                                    .disabled(saving).accessibilityIdentifier("goal.nextCheckpoint")
                            }
                            if goal.state == "active" {
                                Button(recordAttempt == nil ? "记一次进展" : "重试记录") {
                                    let attempt = recordAttempt ?? (UUID(), Date.now.timeIntervalSince1970.milliseconds)
                                    recordAttempt = attempt
                                    Task {
                                        if await update("record_progress", fields: ["occurred_at_ms": attempt.at], key: attempt.key) {
                                            recordAttempt = nil
                                        }
                                    }
                                }.disabled(saving || manual >= 30)
                                    .accessibilityIdentifier("goal.recordProgress")
                            }
                        } else {
                            Text("每周目标 \(progress.weeklyTarget) 次").font(.headline)
                            if goal.state == "active", let next = goal.windows?.first(where: { $0.startsAtMs > Date.now.timeIntervalSince1970.milliseconds }) {
                                Text("下一期于 \(date(next.startsAtMs)) 开始").font(.subheadline).foregroundStyle(AppStyle.secondaryText)
                            }
                        }
                        if goal.state == "active" || goal.state == "paused" {
                            Button("关联任务（已选 \(progress.linkedTaskIds.count)）") { editLinks = true }
                                .disabled(saving).accessibilityIdentifier("goal.linkTasks")
                        }
                        if goal.state == "active" {
                            Button("为下一步设置提醒") {
                                reminderSaved = false
                                draft = GoalReminderDraft(id: goal.id, version: goal.version, title: progress.title)
                            }
                            .disabled(saving).accessibilityIdentifier("goal.nextReminder")
                            if reminderSaved {
                                Text("提醒已创建。如需计入进展，请手动关联任务。").font(.footnote)
                            }
                        }
                    }
                }
                Text("已结束 \(goal.closedWeeks)/4 期 · 已发布 \(goal.reportedWeeks) 份总结")
                Text("时区 \(goal.timeZone)").font(.subheadline).foregroundStyle(AppStyle.secondaryText)
                ForEach(goal.windows ?? []) { window in
                    AppCard {
                        Text("第 \(window.weekNo) 期 · \(window.status)").font(.headline)
                        Text("\(date(window.startsAtMs)) 至 \(date(window.endsAtMs))").font(.subheadline)
                        if let progress = goal.progress {
                            let target = window.checkpointTarget ?? progress.weeklyTarget
                            let reached = window.manualCount >= target
                            let status = reached ? "已达标" : window.editable ? "待达标" : "未达标"
                            Label("检查点 · 手动记录 \(window.manualCount) / \(target) 次 · \(status)",
                                  systemImage: reached ? "checkmark.circle.fill" : "flag")
                                .font(.subheadline).accessibilityElement(children: .combine)
                                .accessibilityIdentifier("goal.checkpoint.\(window.weekNo)")
                            if window.editable && (goal.state == "active" || goal.state == "paused") {
                                Button("设置第 \(window.weekNo) 周检查点") { beginCheckpoint(window, progress) }
                                    .disabled(saving).accessibilityIdentifier("goal.editCheckpoint.\(window.weekNo)")
                            }
                        }
                        Text("检查 \(date(window.dueAtMs))\n补做截止 \(date(window.deadlineMs))").font(.caption).foregroundStyle(AppStyle.secondaryText)
                        if let entries = window.progressEntries, !entries.isEmpty {
                            DisclosureGroup("进展来源 · \(entries.count) 条") {
                                ForEach(entries) { entry in
                                    if let id = entry.taskId {
                                        Button(entry.label + " · " + date(entry.occurredAtMs)) {
                                            Task { await openSource(id) }
                                        }
                                    } else {
                                        Text(entry.label + " · " + date(entry.occurredAtMs)).foregroundStyle(AppStyle.secondaryText)
                                    }
                                }
                            }.accessibilityIdentifier("goal.progressSources.\(window.weekNo)")
                        }
                        if let reason = window.reason { Text(reasonText(reason)).font(.caption).foregroundStyle(AppStyle.secondaryText) }
                        if let message = window.resultMessageId {
                            NavigationLink("查看本期总结") {
                                SourceMessageView(identity: identity, chat: chat, account: account, conversation: goal.conversationId, message: message)
                            }
                        }
                    }
                }
                if goal.state == "active" || goal.state == "paused" {
                    CardActions {
                        if goal.state == "active" {
                            Button("暂停目标") { command = "pause" }
                        } else {
                            Button("恢复目标") { command = "resume" }
                        }
                        Button("取消并撤销授权", role: .destructive) { command = "cancel" }
                    }
                    .disabled(saving)
                }
                if let error { InlineNotice(text: error) }
            }.padding(20)
        }
        .background(AppStyle.background)
        .navigationTitle("目标详情").navigationBarTitleDisplayMode(.inline)
        .task(id: scene) { if scene == .active { await load() } }
        .onChange(of: scene) { _, phase in if phase != .active { generation = UUID() } }
        .refreshable { await load() }
        .sheet(item: $checkpoint) { item in
            NavigationStack {
                Form {
                    Section("按手动记录判定达标") {
                        Picker("目标次数", selection: $checkpointTarget) {
                            ForEach(1...30, id: \.self) { count in Text("\(count) 次").tag(count) }
                        }.pickerStyle(.wheel)
                        Text("只调整第 \(item.id) 周。提醒发布和日历写入仍会显示在进展来源中。")
                            .font(.footnote).foregroundStyle(AppStyle.secondaryText)
                    }
                    if let error { InlineNotice(text: error) }
                    Button("保存检查点") {
                        Task {
                            let fields = ["week_no": item.id, "checkpoint_target": checkpointTarget]
                            if await update("set_checkpoint", fields: fields, key: checkpointKey, version: item.version) {
                                checkpoint = nil
                            }
                        }
                    }.disabled(checkpointTarget == item.target || goal.version != item.version)
                }
                .disabled(saving)
                .navigationTitle("第 \(item.id) 周检查点").navigationBarTitleDisplayMode(.inline)
                .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { checkpoint = nil }.disabled(saving) } }
                .onChange(of: checkpointTarget) { checkpointKey = UUID() }
            }.interactiveDismissDisabled(saving)
        }
        .sheet(item: $draft, onDismiss: { Task { await load() } }) { suggestion in
            ReminderForm(identity: identity, chat: chat, conversation: goal.conversationId, suggestedBy: suggestion) {
                reminderSaved = true
            }
        }
        .sheet(isPresented: $editLinks) {
            if let progress = goal.progress {
                GoalTaskPicker(identity: identity, initial: Set(progress.linkedTaskIds)) { tasks in
                    let id = linkAttempt.flatMap { $0.tasks == tasks ? $0.key : nil } ?? UUID()
                    linkAttempt = (id, tasks)
                    let result = await update("set_tasks", fields: ["task_ids": tasks.map { $0.uuidString.lowercased() }.sorted()], key: id)
                    if result { linkAttempt = nil }
                    return result
                }
            }
        }
        .sheet(item: $sourceTask) { task in
            NavigationStack { TaskDetail(task: task, identity: identity, chat: chat, account: account) { Task { await load() } } }
        }
        .confirmationDialog("确认更改目标？", isPresented: Binding(get: { command != nil }, set: { if !$0 { command = nil } })) {
            if let command { Button(command == "cancel" ? "确认撤销授权" : "确认更改", role: command == "cancel" ? .destructive : nil) { Task { await update(command) } } }
        } message: { Text("暂停会终止在途检查并跳过已到期周期。恢复从之后符合条件的周期继续。取消会结束全部剩余周期。") }
    }
    private func beginCheckpoint(_ week: WeeklyGoalWindow, _ progress: GoalProgress) {
        error = nil
        checkpointKey = UUID()
        checkpointTarget = week.checkpointTarget ?? progress.weeklyTarget
        checkpoint = CheckpointDraft(id: week.weekNo, version: goal.version, target: checkpointTarget)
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
    private func openSource(_ id: UUID) async {
        do {
            let body = try await identity.productRequest("GET", "v1/tasks/" + id.uuidString.lowercased())
            guard identity.snapshot?.userID == account else { return }
            sourceTask = try productDecode(ProductTask.self, from: body)
        } catch {
            self.error = productErrorText(error)
        }
    }

    @discardableResult
    private func update(_ action: String, fields: [String: Any] = [:], key: UUID = UUID(), version: Int64? = nil) async -> Bool {
        guard !saving else { return false }
        command = nil
        generation = UUID()
        saving = true
        defer { saving = false }
        do {
            var body = fields
            body["expected_version"] = version ?? goal.version
            body["command"] = action
            body["idempotency_key"] = key.uuidString.lowercased()
            let data = try await identity.productRequest("PATCH", "v1/goals/" + goal.id.uuidString.lowercased(),
                                                         payload: productBody(body), requestID: key)
            let fresh = try productDecode(WeeklyGoal.self, from: data)
            guard identity.snapshot?.userID == account else { return false }
            goal = fresh
            error = nil
            return true
        } catch {
            guard identity.snapshot?.userID == account else { return false }
            if (error as? IdentityError)?.status == 409 {
                recordAttempt = nil
                linkAttempt = nil
                await load()
                self.error = "目标状态已变化，已刷新。请核对后重新选择操作。"
            } else { self.error = productErrorText(error) }
            return false
        }
    }
}

private struct GoalTaskPicker: View {
    let identity: IdentityStore
    let save: (Set<UUID>) async -> Bool
    @State private var selected: Set<UUID>
    @State private var tasks: [ProductTask] = []
    @State private var cursor: String?
    @State private var state: ListLoadState = .idle
    @State private var saving = false
    @State private var saveFailed = false
    @Environment(\.dismiss) private var dismiss

    init(identity: IdentityStore, initial: Set<UUID>, save: @escaping (Set<UUID>) async -> Bool) {
        self.identity = identity
        self.save = save
        _selected = State(initialValue: initial)
    }

    var body: some View {
        NavigationStack {
            List {
                Section {
                    ForEach(tasks) { task in
                        Toggle(task.title, isOn: Binding(get: { selected.contains(task.id) }, set: { checked in
                            if checked { selected.insert(task.id) } else { selected.remove(task.id) }
                        }))
                        .disabled(selected.count >= 8 && !selected.contains(task.id))
                    }
                    if cursor != nil {
                        Button("加载更多任务") { Task { await load(more: true) } }.disabled(state.isLoading)
                    }
                    ListLoadFeedback(state: state, isEmpty: tasks.isEmpty, retry: { more in Task { await load(more: more) } }) {
                        Text("没有可关联的任务。").foregroundStyle(AppStyle.secondaryText)
                    }
                } header: { Text("已选 \(selected.count) / 8") }
                if saveFailed { InlineNotice(text: "暂未保存，请返回检查目标状态或重试。") }
            }
            .navigationTitle("关联任务")
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() }.disabled(saving) }
                ToolbarItem(placement: .confirmationAction) {
                    Button("保存") {
                        saving = true
                        Task {
                            defer { saving = false }
                            if await save(selected) { dismiss() } else { saveFailed = true }
                        }
                    }.disabled(saving)
                }
            }
            .task { await load() }
        }
    }

    private func load(more: Bool = false) async {
        guard !state.isLoading else { return }
        state = .loading
        do {
            let suffix = more ? cursor.map { "?cursor=" + $0 } ?? "" : ""
            let body = try await identity.productRequest("GET", "v1/tasks" + suffix)
            let page = try productDecode(TaskPage.self, from: body)
            let matches = page.items.filter { $0.goalKind == "action" || $0.goalKind == "notify" }
            tasks = more ? tasks + matches : matches
            cursor = page.nextCursor
            state = .loaded
        } catch {
            state = .failed(productErrorText(error), more: more)
        }
    }
}
