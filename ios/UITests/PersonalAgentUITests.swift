import XCTest

final class PersonalAgentUITests: XCTestCase {
    private var app = XCUIApplication()
    private var controlURL = ""

    override func setUpWithError() throws {
        continueAfterFailure = false
        guard let address = ProcessInfo.processInfo.environment["UI_G02_URL"],
              let control = ProcessInfo.processInfo.environment["UI_CONTROL_URL"],
              let email = ProcessInfo.processInfo.environment["UI_EMAIL"],
              let password = ProcessInfo.processInfo.environment["UI_PASSWORD"] else {
            throw XCTSkip("Run scripts/check-ui.py with the disposable production-server fixture")
        }
        controlURL = control
        app.launch()
        if app.textFields["login.address"].waitForExistence(timeout: 10) {
            replace(app.textFields["login.address"], with: address)
            replace(app.textFields["login.email"], with: email)
            replace(app.secureTextFields["login.password"], with: password)
            tap("开始使用小皮")
        }
        XCTAssertTrue(app.tabBars.buttons["对话"].waitForExistence(timeout: 15))
    }

    override func tearDownWithError() throws {
        if testRun?.hasSucceeded == false {
            capture("失败现场")
            let tree = XCTAttachment(string: app.debugDescription)
            tree.name = "失败控件树"
            tree.lifetime = .keepAlways
            add(tree)
        }
    }

    func testCompleteExistingBusinessJourney() throws {
        capture("对话首页")
        send("Please make a simple walking plan.")
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].waitForExistence(timeout: 15))
        dismissKeyboard()
        capture("真实流式对话结果")
        tap("历史会话")
        XCTAssertTrue(app.staticTexts["之前聊过的事"].waitForExistence(timeout: 5))
        tap("关闭")

        send("Please remember to give three points first.")
        waitForAssistant()
        dismissKeyboard()
        tab("我的")
        tap("小皮记住的事")
        XCTAssertTrue(app.staticTexts["待你确认"].waitForExistence(timeout: 10))
        tap("查看并确认")
        let memory = app.textViews["memory.content"]
        XCTAssertTrue(memory.waitForExistence(timeout: 5))
        replace(memory, with: "Start with three points.")
        tap("确认并启用")
        XCTAssertTrue(app.staticTexts["已生效"].waitForExistence(timeout: 8))
        XCTAssertTrue(app.staticTexts["Start with three points."].exists)
        capture("记忆确认与编辑")
        back()

        tab("任务")
        tap("创建条件提醒")
        tap("为提醒新建对话")
        let instruction = field("task.instruction")
        XCTAssertTrue(instruction.waitForExistence(timeout: 6))
        replace(instruction, with: "UI stretch reminder")
        tap("确认创建提醒")
        XCTAssertTrue(app.buttons.matching(NSPredicate(format: "label CONTAINS 'UI stretch reminder'")).firstMatch.waitForExistence(timeout: 8))
        try control("/legacy-task-limits")
        let task = app.buttons.containing(.staticText, identifier: "UI stretch reminder").firstMatch
        if task.waitForExistence(timeout: 8), task.isHittable { task.tap() }
        else { tap("UI stretch reminder") }
        XCTAssertTrue(app.staticTexts["任务详情"].waitForExistence(timeout: 5))
        XCTAssertTrue(app.staticTexts["允许迟到, 1 分钟"].waitForExistence(timeout: 8))
        capture("任务详情与完整条件")
        tap("编辑提醒")
        let edit = field("task.edit.instruction")
        XCTAssertTrue(edit.waitForExistence(timeout: 5))
        replace(edit, with: "UI stretch reminder updated")
        tap("保存修改")
        XCTAssertTrue(app.staticTexts["UI stretch reminder updated"].waitForExistence(timeout: 8))
        try waitForCount("legacy_limits_preserved", minimum: 1)
        tap("暂停任务")
        XCTAssertTrue(app.staticTexts["已暂停"].waitForExistence(timeout: 7))
        tap("恢复任务")
        try control("/matched-event")
        try waitForCount("completed_tasks", minimum: 1)
        app.swipeDown()
        back()
        capture("任务管理与事件完成")

        tab("建议")
        tap("任务回顾设置")
        switchOn("任务回顾")
        switchOn("已完成的任务")
        switchOn("我确认的记忆")
        tap("确认并保存授权")
        XCTAssertTrue(app.staticTexts["已保存。"].waitForExistence(timeout: 8))
        back()
        try control("/topic-due")
        try waitForCount("published_suggestions", minimum: 1)
        tap("刷新建议")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "结合已确认偏好")).firstMatch.waitForExistence(timeout: 10))
        capture("持久建议与反馈入口")
        tap("反馈")
        tap("有用")

        tab("我的")
        tap("隐私与授权")
        tap("撤回这项授权")
        tap("确认撤回")
        XCTAssertTrue(app.staticTexts["当前没有启用的主动授权"].waitForExistence(timeout: 8))
        capture("授权撤回")
        back()
        tap("小皮记住的事")
        tap("查看来源")
        XCTAssertTrue(app.staticTexts["Please remember to give three points first."].waitForExistence(timeout: 8))
        tap("关闭")
        tap("删除")
        app.sheets.buttons["删除"].tap()
        XCTAssertTrue(app.staticTexts["从你的偏好开始"].waitForExistence(timeout: 8))
        capture("记忆来源与删除")
        back()
        tap("健康与定位")
        XCTAssertTrue(app.buttons["同步监听规则"].waitForExistence(timeout: 5))
        tap("同步监听规则")
        capture("设备监听入口")
        back()
        tap("日历与通知")
        XCTAssertTrue(app.buttons["开启结果通知"].waitForExistence(timeout: 5) || app.buttons["关闭结果通知"].exists)
        back()
        tap("帮助与诊断")
        tap("端侧能力测试")
        XCTAssertTrue(app.buttons["检查今天的步数是否可见"].waitForExistence(timeout: 5))
        capture("端侧诊断入口")
        back(); back()

        tab("对话")
        send("2026-12-01 09:00 to 09:15 Asia/Shanghai create calendar.")
        dismissKeyboard()
        try waitForCount("pending_approvals", minimum: 1)
        tap("待确认事项")
        tap("刷新待处理事项")
        tapApproval()
        tap("允许")
        try waitForCount("ready_calendar", minimum: 1)
        try control("/calendar-unknown")
        try waitForCount("calendar_unknown", minimum: 1)
        tap("刷新待处理事项")
        XCTAssertTrue(app.buttons["已查看系统日历，登记核对结果"].waitForExistence(timeout: 12))
        tap("已查看系统日历，登记核对结果")
        let note = app.alerts.textFields.firstMatch
        if note.exists { replace(note, with: "Synthetic reconciliation after a lost result.") }
        tap("已写入")
        try waitForCount("calendar_success", minimum: 1)
        capture("日历未知结果核对")
        tap("关闭")

        send("Reply slowly so I can cancel this run.")
        tap("取消这次回复")
        try waitForCount("canceled_runs", minimum: 1)
        try control("/network", body: ["state":"offline"])
        send("Please keep this queued message until reconnect.")
        dismissKeyboard()
        XCTAssertTrue(app.staticTexts["待同步"].waitForExistence(timeout: 5))
        capture("离线消息保留")
        try control("/network", body: ["state":"online"])
        tap("对话选项")
        tap("重新同步")
        expectation(for: NSPredicate(format: "exists == false"), evaluatedWith: app.staticTexts["待同步"])
        waitForExpectations(timeout: 10)
        capture("重连后消息提交")
        app.terminate(); app.launch()
        XCTAssertTrue(app.tabBars.buttons["对话"].waitForExistence(timeout: 12))
        capture("Keychain 与冷启动恢复")
        tab("我的")
        tap("账号与连接")
        tap("退出登录")
        try control("/network", body:["state":"offline"])
        tap("退出登录")
        XCTAssertTrue(app.staticTexts["已停止使用本地身份，等待服务端确认退出。"].waitForExistence(timeout: 8))
        try control("/network", body:["state":"online"])
        tap("重试同步")
        XCTAssertTrue(app.buttons["开始使用小皮"].waitForExistence(timeout: 12))
        capture("离线退出与重连撤销")
    }

    func testNewConversationFromTaskDetailCanSend() throws {
        tab("任务")
        tap("创建条件提醒")
        tap("为提醒新建对话")
        let instruction = field("task.instruction")
        XCTAssertTrue(instruction.waitForExistence(timeout: 8))
        replace(instruction, with: "Review navigation reminder")
        tap("确认创建提醒")
        tap("Review navigation reminder")
        XCTAssertTrue(app.staticTexts["任务详情"].waitForExistence(timeout: 8))
        app.swipeUp()
        tap("打开相关对话")
        tap("对话选项")
        tap("新建对话")

        let text = "Synthetic message in the newly created conversation"
        let input = field("chat.input")
        XCTAssertTrue(input.waitForExistence(timeout: 8))
        replace(input, with: text)
        tap("发送消息")
        dismissKeyboard()
        XCTAssertNotEqual(input.value as? String, text, "Sending must clear the active conversation's composer")
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].waitForExistence(timeout: 15))
        capture("关联对话新建后发送成功")

        app.terminate(); app.launch()
        XCTAssertTrue(app.tabBars.buttons["对话"].waitForExistence(timeout: 12))
        tap("历史会话")
        tap(text)
        XCTAssertTrue(app.staticTexts[text].waitForExistence(timeout: 8))
        XCTAssertTrue(app.staticTexts["从轻松的安排开始"].waitForExistence(timeout: 8))
        capture("新会话消息冷启动后补读成功")
    }

    func testSystemCalendarAndAccountDeletion() throws {
        send("2026-12-01 10:00 to 10:15 Asia/Shanghai create calendar.")
        dismissKeyboard()
        try waitForCount("pending_approvals", minimum: 1)
        tap("待确认事项")
        tap("刷新待处理事项")
        tapApproval()
        tap("允许")
        try waitForCount("ready_calendar", minimum: 1)
        tap("刷新待处理事项")
        let command = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'calendar.command.'")).firstMatch
        XCTAssertTrue(command.waitForExistence(timeout: 8))
        command.tap()
        tap("写入")
        let system = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let permission = system.alerts.firstMatch
        if permission.waitForExistence(timeout: 5) {
            let add = permission.buttons.matching(NSPredicate(format:
                "label CONTAINS[c] 'Add' OR label CONTAINS '添加' OR label == '允许'")).firstMatch
            XCTAssertTrue(add.exists, "Expected the system write-only calendar permission")
            add.tap()
        }
        XCTAssertTrue(app.staticTexts["已写入并回传"].waitForExistence(timeout: 12))
        try waitForCount("calendar_success", minimum: 2)
        capture("EventKit 写入与服务端回传")
        tap("关闭")
        tab("我的")
        tap("账号与连接")
        tap("删除账号与数据")
        tap("删除账号")
        XCTAssertTrue(app.buttons["开始使用小皮"].waitForExistence(timeout: 12))
        try waitForCount("active_users", minimum: 0, maximum: 0)
        try waitForCount("assistant_messages", minimum: 0, maximum: 0)
        capture("合成账号删除完成")
    }

    private func tapApproval() {
        let item = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'approval.'")).firstMatch
        XCTAssertTrue(item.waitForExistence(timeout: 8))
        item.tap()
    }
    private func switchOn(_ label: String) {
        let control = app.switches[label]
        XCTAssertTrue(control.waitForExistence(timeout: 8))
        let ready = NSPredicate(format: "enabled == true")
        expectation(for: ready, evaluatedWith: control)
        waitForExpectations(timeout: 8)
        if (control.value as? String) == "0" {
            control.coordinate(withNormalizedOffset: CGVector(dx: 0.9, dy: 0.5)).tap()
        }
        expectation(for: NSPredicate(format: "value == '1'"), evaluatedWith: control)
        waitForExpectations(timeout: 5)
    }
    private func field(_ identifier: String) -> XCUIElement {
        let textView = app.textViews[identifier]
        return textView.exists ? textView : app.textFields[identifier]
    }
    private func send(_ text: String) {
        let input = field("chat.input")
        XCTAssertTrue(input.waitForExistence(timeout: 6))
        replace(input, with: text)
        tap("发送消息")
    }
    private func dismissKeyboard() {
        if app.buttons["完成"].exists && app.buttons["完成"].isHittable { app.buttons["完成"].tap() }
    }
    private func waitForAssistant() {
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format:"label CONTAINS %@", "已收到操作结果")).firstMatch.waitForExistence(timeout:15))
    }
    private func replace(_ element: XCUIElement, with value: String) {
        element.tap()
        let existing = element.value as? String ?? ""
        if !existing.isEmpty && existing != element.placeholderValue {
            // A multiline field may place the caret before its current text.
            // Triple-tap selects the current paragraph before replacing it.
            element.tap(withNumberOfTaps: 3, numberOfTouches: 1)
            element.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: existing.count))
        }
        element.typeText(value)
        if element.elementType != .secureTextField {
            XCTAssertEqual(element.value as? String, value)
        }
    }
    private func tap(_ label: String) {
        let exact = app.buttons[label].firstMatch
        let element = exact.exists ? exact : app.buttons.matching(NSPredicate(format: "label CONTAINS %@", label)).firstMatch
        XCTAssertTrue(element.waitForExistence(timeout: 8), "Missing button \(label)")
        for _ in 0..<5 {
            if element.isHittable { break }
            app.swipeUp()
        }
        element.tap()
    }
    private func tab(_ label: String) {
        dismissKeyboard()
        let item = app.tabBars.buttons[label]
        XCTAssertTrue(item.waitForExistence(timeout: 5))
        item.tap()
    }
    private func back() {
        let buttons = app.navigationBars.buttons.allElementsBoundByIndex
        guard let button = buttons.first(where: \.isHittable) else { XCTFail("No navigation back button"); return }
        button.tap()
    }
    private func capture(_ name: String) {
        let attachment = XCTAttachment(screenshot: app.screenshot())
        attachment.name = name
        attachment.lifetime = .keepAlways
        add(attachment)
    }
    private func control(_ path: String, body: [String:String] = [:]) throws {
        var request = URLRequest(url: URL(string: controlURL + path)!)
        request.httpMethod = "POST"
        request.httpBody = try JSONSerialization.data(withJSONObject: body)
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        let done = expectation(description: path)
        var failure: Error?
        URLSession.shared.dataTask(with: request) { _, response, error in
            failure = error
            if let response = response as? HTTPURLResponse, response.statusCode != 200 {
                failure = NSError(domain: "fixture", code: response.statusCode)
            }
            done.fulfill()
        }.resume()
        wait(for: [done], timeout: 10)
        if let failure { throw failure }
    }
    private func waitForCount(_ key: String, minimum: Int, maximum: Int = .max) throws {
        let deadline = Date().addingTimeInterval(15)
        while Date() < deadline {
            let done = expectation(description: key)
            var count = -1
            URLSession.shared.dataTask(with: URL(string: controlURL + "/status")!) { data, _, _ in
                if let data, let counts = try? JSONSerialization.jsonObject(with: data) as? [String:Int] { count = counts[key] ?? -1 }
                done.fulfill()
            }.resume()
            wait(for:[done], timeout:5)
            if count >= minimum && count <= maximum {
                let record = XCTAttachment(string: "\(key)=\(count), required>=\(minimum)")
                record.name = "数据库结果-" + key
                record.lifetime = .keepAlways
                add(record)
                return
            }
            Thread.sleep(forTimeInterval:0.25)
        }
        XCTFail("Missing persisted result \(key)")
    }
}
