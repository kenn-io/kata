import Foundation
import Testing
@testable import KataRemindersCore

@Suite("Apple Reminders wire protocol")
struct ProtocolTests {
    private let list = ReminderList(id: "list-work", name: "Work", canWrite: true)
    private let open = Reminder(
        id: "rem-open",
        listID: "list-work",
        title: "Write plan",
        notes: "Use fixture data only",
        completed: false,
        priority: 5,
        dueAt: "2026-12-19T16:00:00.000Z",
        startAt: "2026-12-19T15:00:00.000Z",
        updatedAt: "2026-12-19T08:00:00.000Z"
    )
    private let done = Reminder(
        id: "rem-done",
        listID: "list-work",
        title: "Already done",
        notes: "",
        completed: true,
        priority: 0,
        isRecurring: false,
        updatedAt: "2026-12-18T08:00:00.000Z"
    )

    @Test("date-only components preserve their source calendar date")
    func dateOnlyDueDate() {
        let pacific = TimeZone(secondsFromGMT: -8 * 60 * 60)!
        var components = DateComponents()
        components.year = 2026
        components.month = 12
        components.day = 19
        components.timeZone = pacific

        #expect(
            ReminderDateFormatting.string(from: components, currentTimeZone: pacific) ==
                "2026-12-19T00:00:00.000Z"
        )
    }

    @Test("snapshot keeps completed reminders and metadata")
    func snapshotIncludesCompleted() throws {
        let store = FixtureStore(lists: [list], reminders: [open, done])
        let outcome = ReminderCommandRunner(store: store).execute(#"{"version":1,"action":"snapshot","list_id":"list-work"}"#.data(using: .utf8)!)

        #expect(outcome.succeeded)
        let response = try JSONDecoder().decode(SnapshotFixtureResponse.self, from: outcome.data)
        #expect(response.complete)
        #expect(response.list.id == "list-work")
        #expect(response.list.canWrite)
        #expect(response.reminders.count == 2)
        #expect(response.reminders.contains(where: { $0.id == "rem-done" && $0.completed }))
    }

    @Test("authorization and list discovery are explicit setup actions")
    func authorizeAndDiscover() throws {
        let store = FixtureStore(lists: [list], reminders: [])
        let runner = ReminderCommandRunner(store: store)
        let authorized = runner.execute(#"{"version":1,"action":"authorize"}"#.data(using: .utf8)!)
        let discovered = runner.execute(#"{"version":1,"action":"lists"}"#.data(using: .utf8)!)

        #expect(authorized.succeeded)
        #expect(discovered.succeeded)
        let authorization = try JSONDecoder().decode(AuthorizationFixtureResponse.self, from: authorized.data)
        let response = try JSONDecoder().decode(ListsFixtureResponse.self, from: discovered.data)
        #expect(authorization.version == 1)
        #expect(authorization.ok)
        #expect(response.lists.map(\.id) == ["list-work"])
        #expect(response.lists[0].canWrite)
    }

    @Test("get is scoped to the selected list")
    func getRequiresExactList() throws {
        let store = FixtureStore(lists: [list], reminders: [open])
        let outcome = ReminderCommandRunner(store: store).execute(#"{"version":1,"action":"get","list_id":"other","reminder_id":"rem-open"}"#.data(using: .utf8)!)

        #expect(!outcome.succeeded)
        #expect(errorCode(outcome) == "list_not_found")
    }

    @Test("denied authorization returns a safe structured error")
    func deniedAccess() {
        let store = FixtureStore(lists: [list], reminders: [open], authorization: .denied)
        let outcome = ReminderCommandRunner(store: store).execute(#"{"version":1,"action":"lists"}"#.data(using: .utf8)!)

        #expect(!outcome.succeeded)
        #expect(errorCode(outcome) == "permission_denied")
        #expect(String(decoding: outcome.data, as: UTF8.self).contains("Write plan") == false)
    }

    @Test("read-only lists reject status writes")
    func readOnlyList() {
        let readOnly = ReminderList(id: "list-read", name: "Read only", canWrite: false)
        let reminder = Reminder(id: "rem-read", listID: readOnly.id, title: "Nope", notes: "", completed: false, priority: 0)
        let store = FixtureStore(lists: [readOnly], reminders: [reminder])
        let outcome = ReminderCommandRunner(store: store).execute(#"{"version":1,"action":"set_completed","list_id":"list-read","reminder_id":"rem-read","completed":true}"#.data(using: .utf8)!)

        #expect(!outcome.succeeded)
        #expect(errorCode(outcome) == "permission_denied")
        #expect(store.setCompletedCalls == 0)
        #expect(store.reminderValue(id: "rem-read")?.completed == false)
    }

    @Test("recurring reminders are not writable")
    func recurringIsGuarded() {
        let recurring = Reminder(id: "rem-repeat", listID: list.id, title: "Repeat", notes: "", completed: false, priority: 0, isRecurring: true)
        let store = FixtureStore(lists: [list], reminders: [recurring])
        let outcome = ReminderCommandRunner(store: store).execute(#"{"version":1,"action":"set_completed","list_id":"list-work","reminder_id":"rem-repeat","completed":true}"#.data(using: .utf8)!)

        #expect(!outcome.succeeded)
        #expect(errorCode(outcome) == "unsupported")
        #expect(store.reminderValue(id: "rem-repeat")?.completed == false)
    }

    @Test("completion can close and reopen after verified readback")
    func completionRoundTrip() throws {
        let store = FixtureStore(lists: [list], reminders: [open])
        let runner = ReminderCommandRunner(store: store)
        let close = runner.execute(#"{"version":1,"action":"set_completed","list_id":"list-work","reminder_id":"rem-open","completed":true}"#.data(using: .utf8)!)
        let reopen = runner.execute(#"{"version":1,"action":"set_completed","list_id":"list-work","reminder_id":"rem-open","completed":false}"#.data(using: .utf8)!)

        #expect(close.succeeded)
        #expect(reopen.succeeded)
        #expect(store.reminderValue(id: "rem-open")?.completed == false)
        let response = try JSONDecoder().decode(SnapshotFixtureResponse.self, from: reopen.data)
        #expect(response.reminders.count == 1)
        #expect(response.reminders[0].completed == false)
    }

    @Test("completion requires an exact post-write readback")
    func completionReadbackMismatch() {
        let mismatch = Reminder(
            id: open.id,
            listID: open.listID,
            title: open.title,
            notes: open.notes,
            completed: false,
            priority: open.priority,
            dueAt: open.dueAt,
            startAt: open.startAt,
            updatedAt: open.updatedAt
        )
        let store = FixtureStore(
            lists: [list],
            reminders: [open],
            readbackOverrides: [open.id: mismatch]
        )
        let outcome = ReminderCommandRunner(store: store).execute(#"{"version":1,"action":"set_completed","list_id":"list-work","reminder_id":"rem-open","completed":true}"#.data(using: .utf8)!)

        #expect(!outcome.succeeded)
        #expect(errorCode(outcome) == "write_failed")
        #expect(store.setCompletedCalls == 1)
        #expect(store.reminderCalls == 3)
        #expect(store.reminderValue(id: open.id)?.completed == true)
    }

    @Test("completion readback failures are reported as uncertain writes")
    func completionReadbackFailure() {
        let store = FixtureStore(
            lists: [list],
            reminders: [open],
            readbackFailureOnCall: 3
        )
        let outcome = ReminderCommandRunner(store: store).execute(#"{"version":1,"action":"set_completed","list_id":"list-work","reminder_id":"rem-open","completed":true}"#.data(using: .utf8)!)

        #expect(!outcome.succeeded)
        #expect(errorCode(outcome) == "write_failed")
        #expect(store.setCompletedCalls == 1)
        #expect(store.reminderCalls == 3)
        #expect(store.reminderValue(id: open.id)?.completed == true)
    }

    @Test("create is scoped and returned only after readback")
    func createAndReadback() throws {
        let store = FixtureStore(lists: [list], reminders: [])
        let outcome = ReminderCommandRunner(store: store).execute(#"{"version":1,"action":"create","list_id":"list-work","title":"Published","notes":"Body"}"#.data(using: .utf8)!)

        #expect(outcome.succeeded)
        let response = try JSONDecoder().decode(SnapshotFixtureResponse.self, from: outcome.data)
        #expect(response.reminders.count == 1)
        #expect(response.reminders[0].title == "Published")
        #expect(response.reminders[0].notes == "Body")
        #expect(response.reminders[0].listID == "list-work")
    }

    @Test("create requires an exact post-write readback")
    func createReadbackMismatch() {
        let mismatch = Reminder(
            id: "created-other",
            listID: list.id,
            title: "Published",
            notes: "Body",
            completed: false,
            priority: 0
        )
        let store = FixtureStore(
            lists: [list],
            reminders: [],
            readbackOverrides: ["created-1": mismatch]
        )
        let outcome = ReminderCommandRunner(store: store).execute(#"{"version":1,"action":"create","list_id":"list-work","title":"Published","notes":"Body"}"#.data(using: .utf8)!)

        #expect(!outcome.succeeded)
        #expect(errorCode(outcome) == "write_failed")
        #expect(store.createCalls == 1)
        #expect(store.reminderCalls == 1)
    }

    @Test("create readback failures are reported as uncertain writes")
    func createReadbackFailure() {
        let store = FixtureStore(
            lists: [list],
            reminders: [],
            readbackFailureOnCall: 1
        )
        let outcome = ReminderCommandRunner(store: store).execute(#"{"version":1,"action":"create","list_id":"list-work","title":"Published","notes":"Body"}"#.data(using: .utf8)!)

        #expect(!outcome.succeeded)
        #expect(errorCode(outcome) == "write_failed")
        #expect(store.createCalls == 1)
        #expect(store.reminderCalls == 1)
    }

    @Test("oversized requests are rejected before constructing the store")
    func oversizedRequest() {
        var factoryCalls = 0
        let runner = ReminderCommandRunner(storeFactory: {
            factoryCalls += 1
            return FixtureStore(lists: [self.list], reminders: [])
        })
        var input = Data(#"{"version":1,"action":"create","list_id":"list-work","title":""#.utf8)
        input.append(Data(repeating: 0x78, count: maxWireRequestBytes))
        input.append(Data("\"}".utf8))

        let outcome = runner.execute(input)

        #expect(!outcome.succeeded)
        #expect(errorCode(outcome) == "invalid_request")
        #expect(factoryCalls == 0)
    }

    @Test("malformed and out-of-scope fields fail closed")
    func invalidRequests() {
        let store = FixtureStore(lists: [list], reminders: [open])
        let runner = ReminderCommandRunner(store: store)
        let malformed = runner.execute(Data("not json".utf8))
        let extraField = runner.execute(#"{"version":1,"action":"lists","list_id":"list-work"}"#.data(using: .utf8)!)
        let emptyID = runner.execute(#"{"version":1,"action":"snapshot","list_id":""}"#.data(using: .utf8)!)
        let futureVersion = runner.execute(#"{"version":2,"action":"lists"}"#.data(using: .utf8)!)
        let unsupportedField = runner.execute(#"{"version":1,"action":"create","list_id":"list-work","title":"Nope","due_at":"2026-12-19T00:00:00Z"}"#.data(using: .utf8)!)

        #expect(!malformed.succeeded)
        #expect(!extraField.succeeded)
        #expect(!emptyID.succeeded)
        #expect(!futureVersion.succeeded)
        #expect(!unsupportedField.succeeded)
        #expect(errorCode(malformed) == "invalid_request")
        #expect(errorCode(extraField) == "invalid_request")
        #expect(errorCode(emptyID) == "invalid_request")
        #expect(errorCode(futureVersion) == "invalid_request")
        #expect(errorCode(unsupportedField) == "invalid_request")
    }

    private func errorCode(_ outcome: CommandOutcome) -> String? {
        struct ErrorEnvelope: Decodable {
            struct Body: Decodable { let code: String }
            let error: Body
        }
        return try? JSONDecoder().decode(ErrorEnvelope.self, from: outcome.data).error.code
    }
}

private struct SnapshotFixtureResponse: Decodable {
    struct List: Decodable {
        let id: String
        let canWrite: Bool

        private enum CodingKeys: String, CodingKey {
            case id
            case canWrite = "can_write"
        }
    }

    let complete: Bool
    let list: List
    let reminders: [Reminder]
}

private struct AuthorizationFixtureResponse: Decodable {
    let version: Int
    let ok: Bool
}

private struct ListsFixtureResponse: Decodable {
    struct List: Decodable {
        let id: String
        let canWrite: Bool

        private enum CodingKeys: String, CodingKey {
            case id
            case canWrite = "can_write"
        }
    }

    let lists: [List]
}

private final class FixtureStore: ReminderStore {
    enum Authorization { case granted, denied }

    private(set) var values: [String: Reminder]
    private(set) var reminderCalls = 0
    private(set) var setCompletedCalls = 0
    private(set) var createCalls = 0
    private let availableLists: [String: ReminderList]
    private let authorization: Authorization
    private let readbackOverrides: [String: Reminder]
    private let readbackFailureOnCall: Int?
    private var nextID = 1

    init(
        lists: [ReminderList],
        reminders: [Reminder],
        authorization: Authorization = .granted,
        readbackOverrides: [String: Reminder] = [:],
        readbackFailureOnCall: Int? = nil
    ) {
        availableLists = Dictionary(uniqueKeysWithValues: lists.map { ($0.id, $0) })
        values = Dictionary(uniqueKeysWithValues: reminders.map { ($0.id, $0) })
        self.authorization = authorization
        self.readbackOverrides = readbackOverrides
        self.readbackFailureOnCall = readbackFailureOnCall
    }

    func authorize() throws {
        guard authorization == .granted else { throw ReminderStoreError.permissionDenied }
    }

    func lists() throws -> [ReminderList] {
        try requireAuthorization()
        return Array(availableLists.values).sorted { $0.id < $1.id }
    }

    func list(id: String) throws -> ReminderList {
        try requireAuthorization()
        guard let list = availableLists[id] else { throw ReminderStoreError.listNotFound }
        return list
    }

    func reminders(in listID: String) throws -> [Reminder] {
        _ = try list(id: listID)
        return values.values.filter { $0.listID == listID }.sorted { $0.id < $1.id }
    }

    func reminder(listID: String, id: String) throws -> Reminder {
        reminderCalls += 1
        _ = try list(id: listID)
        if readbackFailureOnCall == reminderCalls {
            throw ReminderStoreError.reminderNotFound
        }
        if let override = readbackOverrides[id] {
            return override
        }
        guard let value = values[id], value.listID == listID else { throw ReminderStoreError.reminderNotFound }
        return value
    }

    func setCompleted(listID: String, reminderID: String, completed: Bool) throws -> Reminder {
        setCompletedCalls += 1
        let list = try list(id: listID)
        guard list.canWrite else { throw ReminderStoreError.permissionDenied }
        let value = try reminder(listID: listID, id: reminderID)
        let updated = Reminder(
            id: value.id,
            listID: value.listID,
            title: value.title,
            notes: value.notes,
            completed: completed,
            priority: value.priority,
            dueAt: value.dueAt,
            startAt: value.startAt,
            isRecurring: value.isRecurring,
            updatedAt: value.updatedAt
        )
        values[reminderID] = updated
        return updated
    }

    func create(listID: String, title: String, notes: String) throws -> Reminder {
        createCalls += 1
        let list = try list(id: listID)
        guard list.canWrite else { throw ReminderStoreError.permissionDenied }
        let id = "created-\(nextID)"
        nextID += 1
        let value = Reminder(id: id, listID: listID, title: title, notes: notes, completed: false, priority: 0)
        values[id] = value
        return value
    }

    func reminderValue(id: String) -> Reminder? { values[id] }

    private func requireAuthorization() throws {
        guard authorization == .granted else { throw ReminderStoreError.permissionDenied }
    }
}
