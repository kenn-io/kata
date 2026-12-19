import Foundation

public let wireVersion = 1
public let maxWireRequestBytes = 1 << 20

public struct ReminderList: Codable, Equatable, Sendable {
    public let id: String
    public let name: String
    public let canWrite: Bool

    public init(id: String, name: String, canWrite: Bool) {
        self.id = id
        self.name = name
        self.canWrite = canWrite
    }

    private enum CodingKeys: String, CodingKey {
        case id
        case name
        case canWrite = "can_write"
    }
}

public struct Reminder: Codable, Equatable, Sendable {
    public let id: String
    public let listID: String
    public let title: String
    public let notes: String
    public let completed: Bool
    public let priority: Int
    public let dueAt: String?
    public let startAt: String?
    public let isRecurring: Bool
    public let updatedAt: String?

    public init(
        id: String,
        listID: String,
        title: String,
        notes: String,
        completed: Bool,
        priority: Int,
        dueAt: String? = nil,
        startAt: String? = nil,
        isRecurring: Bool = false,
        updatedAt: String? = nil
    ) {
        self.id = id
        self.listID = listID
        self.title = title
        self.notes = notes
        self.completed = completed
        self.priority = priority
        self.dueAt = dueAt
        self.startAt = startAt
        self.isRecurring = isRecurring
        self.updatedAt = updatedAt
    }

    private enum CodingKeys: String, CodingKey {
        case id
        case listID = "list_id"
        case title
        case notes
        case completed
        case priority
        case dueAt = "due_at"
        case startAt = "start_at"
        case isRecurring = "is_recurring"
        case updatedAt = "updated_at"
    }
}

public struct ReminderRequest: Decodable, Sendable {
    public let version: Int
    public let action: String
    public let listID: String?
    public let reminderID: String?
    public let completed: Bool?
    public let title: String?
    public let notes: String?

    public init(
        version: Int = wireVersion,
        action: String,
        listID: String? = nil,
        reminderID: String? = nil,
        completed: Bool? = nil,
        title: String? = nil,
        notes: String? = nil
    ) {
        self.version = version
        self.action = action
        self.listID = listID
        self.reminderID = reminderID
        self.completed = completed
        self.title = title
        self.notes = notes
    }

    private enum CodingKeys: String, CodingKey {
        case version
        case action
        case listID = "list_id"
        case reminderID = "reminder_id"
        case completed
        case title
        case notes
    }
}

public enum ReminderStoreError: Error, Equatable, Sendable {
    case permissionDenied
    case unavailable
    case listNotFound
    case reminderNotFound
    case invalidRequest
    case unsupported
    case partial
    case writeFailed
    case ambiguous
}

public protocol ReminderStore {
    func authorize() throws
    func lists() throws -> [ReminderList]
    func list(id: String) throws -> ReminderList
    func reminders(in listID: String) throws -> [Reminder]
    func reminder(listID: String, id: String) throws -> Reminder
    func setCompleted(listID: String, reminderID: String, completed: Bool) throws -> Reminder
    func create(listID: String, title: String, notes: String) throws -> Reminder
}

public struct CommandOutcome: Sendable {
    public let data: Data
    public let succeeded: Bool

    public init(data: Data, succeeded: Bool) {
        self.data = data
        self.succeeded = succeeded
    }
}

public final class ReminderCommandRunner {
    private let makeStore: () -> any ReminderStore
    private lazy var store: any ReminderStore = makeStore()
    private let encoder: JSONEncoder

    public init(store: any ReminderStore) {
        makeStore = { store }
        encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
    }

    public init(storeFactory: @escaping () -> any ReminderStore) {
        makeStore = storeFactory
        encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
    }

    public func execute(_ data: Data) -> CommandOutcome {
        guard data.count <= maxWireRequestBytes else {
            return failure(.invalidRequest)
        }
        do {
            try validateObjectKeys(data)
            let request = try JSONDecoder().decode(ReminderRequest.self, from: data)
            try validate(request)
            return try success(for: request)
        } catch let error as ReminderStoreError {
            return failure(error)
        } catch {
            return failure(.invalidRequest)
        }
    }

    private func validateObjectKeys(_ data: Data) throws {
        let object = try JSONSerialization.jsonObject(with: data)
        guard let fields = object as? [String: Any] else {
            throw ReminderStoreError.invalidRequest
        }
        let allowed = Set(["version", "action", "list_id", "reminder_id", "completed", "title", "notes"])
        guard fields.keys.allSatisfy({ allowed.contains($0) }) else {
            throw ReminderStoreError.invalidRequest
        }
    }

    private func validate(_ request: ReminderRequest) throws {
        guard request.version == wireVersion else {
            throw ReminderStoreError.invalidRequest
        }
        let actions = ["authorize", "lists", "snapshot", "get", "set_completed", "create"]
        guard actions.contains(request.action) else {
            throw ReminderStoreError.invalidRequest
        }

        switch request.action {
        case "authorize", "lists":
            guard request.listID == nil, request.reminderID == nil, request.completed == nil,
                  request.title == nil, request.notes == nil else {
                throw ReminderStoreError.invalidRequest
            }
        case "snapshot":
            guard let listID = request.listID else { throw ReminderStoreError.invalidRequest }
            try validateID(listID)
            guard request.reminderID == nil, request.completed == nil, request.title == nil,
                  request.notes == nil else {
                throw ReminderStoreError.invalidRequest
            }
        case "get":
            guard let listID = request.listID, let reminderID = request.reminderID else {
                throw ReminderStoreError.invalidRequest
            }
            try validateID(listID)
            try validateID(reminderID)
            guard request.completed == nil, request.title == nil, request.notes == nil else {
                throw ReminderStoreError.invalidRequest
            }
        case "set_completed":
            guard let listID = request.listID, let reminderID = request.reminderID,
                  request.completed != nil else {
                throw ReminderStoreError.invalidRequest
            }
            try validateID(listID)
            try validateID(reminderID)
            guard request.title == nil, request.notes == nil else {
                throw ReminderStoreError.invalidRequest
            }
        case "create":
            guard let listID = request.listID, let title = request.title else {
                throw ReminderStoreError.invalidRequest
            }
            try validateID(listID)
            try validateText(title)
            if let notes = request.notes {
                try validateText(notes)
            }
            guard !title.isEmpty, request.reminderID == nil, request.completed == nil else {
                throw ReminderStoreError.invalidRequest
            }
        default:
            throw ReminderStoreError.invalidRequest
        }
    }

    private func validateID(_ value: String) throws {
        guard !value.isEmpty, !value.unicodeScalars.contains(where: { $0.value == 0 }) else {
            throw ReminderStoreError.invalidRequest
        }
    }

    private func validateText(_ value: String) throws {
        guard !value.unicodeScalars.contains(where: { $0.value == 0 }) else {
            throw ReminderStoreError.invalidRequest
        }
    }

    private func success(for request: ReminderRequest) throws -> CommandOutcome {
        switch request.action {
        case "authorize":
            try store.authorize()
            return encode(AuthorizationResponse())
        case "lists":
            return encode(ListsResponse(lists: try store.lists()))
        case "snapshot":
            return try snapshot(listID: request.listID!)
        case "get":
            return try get(listID: request.listID!, reminderID: request.reminderID!)
        case "set_completed":
            return try setCompleted(
                listID: request.listID!,
                reminderID: request.reminderID!,
                completed: request.completed!
            )
        case "create":
            return try create(
                listID: request.listID!,
                title: request.title!,
                notes: request.notes ?? ""
            )
        default:
            throw ReminderStoreError.invalidRequest
        }
    }

    private func snapshot(listID: String) throws -> CommandOutcome {
        let list = try store.list(id: listID)
        return encode(ReminderResponse(list: list, reminders: try store.reminders(in: listID)))
    }

    private func get(listID: String, reminderID: String) throws -> CommandOutcome {
        let list = try store.list(id: listID)
        let reminder = try store.reminder(listID: listID, id: reminderID)
        return encode(ReminderResponse(list: list, reminders: [reminder]))
    }

    private func setCompleted(listID: String, reminderID: String, completed: Bool) throws -> CommandOutcome {
        let list = try store.list(id: listID)
        guard list.canWrite else { throw ReminderStoreError.permissionDenied }
        let before = try store.reminder(listID: listID, id: reminderID)
        guard !before.isRecurring else { throw ReminderStoreError.unsupported }

        _ = try store.setCompleted(listID: listID, reminderID: reminderID, completed: completed)
        let after: Reminder
        do {
            after = try store.reminder(listID: listID, id: reminderID)
        } catch {
            throw ReminderStoreError.writeFailed
        }
        guard after.completed == completed, after.listID == listID, after.id == reminderID else {
            throw ReminderStoreError.writeFailed
        }
        return encode(ReminderResponse(list: list, reminders: [after]))
    }

    private func create(listID: String, title: String, notes: String) throws -> CommandOutcome {
        let list = try store.list(id: listID)
        guard list.canWrite else { throw ReminderStoreError.permissionDenied }

        let created = try store.create(listID: listID, title: title, notes: notes)
        let after: Reminder
        do {
            after = try store.reminder(listID: listID, id: created.id)
        } catch {
            throw ReminderStoreError.writeFailed
        }
        guard after.id == created.id, after.listID == listID, after.title == title, after.notes == notes else {
            throw ReminderStoreError.writeFailed
        }
        return encode(ReminderResponse(list: list, reminders: [after]))
    }

    private func encode<T: Encodable>(_ value: T) -> CommandOutcome {
        do {
            return CommandOutcome(data: try encoder.encode(value), succeeded: true)
        } catch {
            return failure(.unavailable)
        }
    }

    private func failure(_ error: ReminderStoreError) -> CommandOutcome {
        let envelope = ErrorResponse(error: error)
        do {
            return CommandOutcome(data: try encoder.encode(envelope), succeeded: false)
        } catch {
            return CommandOutcome(
                data: Data(#"{"version":1,"ok":false,"error":{"code":"unavailable","retryable":true,"message":"native helper unavailable"}}"#.utf8),
                succeeded: false
            )
        }
    }
}

private struct ListsResponse: Encodable {
    let version = wireVersion
    let ok = true
    let lists: [ReminderList]
}

private struct AuthorizationResponse: Encodable {
    let version = wireVersion
    let ok = true
}

private struct ReminderResponse: Encodable {
    let version = wireVersion
    let ok = true
    let list: ReminderList
    let complete = true
    let reminders: [Reminder]
}

private struct ErrorResponse: Encodable {
    let version = wireVersion
    let ok = false
    let error: ErrorBody

    init(error: ReminderStoreError) {
        self.error = ErrorBody(error)
    }
}

private struct ErrorBody: Encodable {
    let code: String
    let retryable: Bool
    let message: String

    init(_ error: ReminderStoreError) {
        switch error {
        case .permissionDenied:
            code = "permission_denied"
            retryable = false
            message = "Reminders access is denied or the list is read-only"
        case .unavailable:
            code = "unavailable"
            retryable = true
            message = "Reminders are unavailable"
        case .listNotFound:
            code = "list_not_found"
            retryable = false
            message = "The requested reminder list was not found"
        case .reminderNotFound:
            code = "reminder_not_found"
            retryable = false
            message = "The requested reminder was not found in the list"
        case .invalidRequest:
            code = "invalid_request"
            retryable = false
            message = "The helper request is invalid"
        case .unsupported:
            code = "unsupported"
            retryable = false
            message = "The requested reminder operation is unsupported"
        case .partial:
            code = "partial"
            retryable = true
            message = "The reminder response was incomplete"
        case .writeFailed:
            code = "write_failed"
            retryable = true
            message = "The reminder change could not be verified"
        case .ambiguous:
            code = "ambiguous"
            retryable = false
            message = "The reminder change was ambiguous"
        }
    }
}
