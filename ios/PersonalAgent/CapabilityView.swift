import SwiftUI

struct CapabilityView: View {
    @ObservedObject var probe: CapabilityProbe
    @State private var confirmCalendar = false

    var body: some View {
        List {
            Section("健康") {
                Button("申请步数读取并开启后台观察") { Task { await probe.enableSteps() } }
                Button("检查今天的步数是否可见") { Task { await probe.readSteps() } }
                Button("停止后台观察") { Task { await probe.disableSteps() } }
            }
            Section("定位") {
                Button("申请定位权限") { probe.askLocation() }
                Button("在当前位置登记测试围栏") { probe.registerRegion() }
                Button("停止测试围栏") { probe.stopRegion() }
            }
            Section("日历与通知") {
                Button("写入测试日程") { confirmCalendar = true }
                Button("检查 APNs 注册") { Task { await probe.registerPush() } }
            }
            Section("本机验收记录") {
                if !probe.entries.isEmpty {
                    ShareLink(item: probe.entries.joined(separator: "\n")) { Label("导出记录", systemImage: "square.and.arrow.up") }
                    Button("清空记录", role: .destructive) { probe.clearJournal() }
                }
                ForEach(Array(probe.entries.enumerated()), id: \.offset) { _, entry in
                    Text(entry).font(.footnote).textSelection(.enabled)
                }
            }
        }
        .navigationTitle("端侧能力测试")
        .confirmationDialog("将在默认日历中新增一条 5 分钟的测试日程。", isPresented: $confirmCalendar, titleVisibility: .visible) {
            Button("写入测试日程") { Task { await probe.writeCalendarEvent() } }
            Button("取消", role: .cancel) {}
        }
    }
}
