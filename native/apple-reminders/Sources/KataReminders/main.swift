import Darwin
import Foundation
import KataRemindersCore

@main
struct KataReminders {
    static func main() {
        let input = readStandardInput()
        let runner = ReminderCommandRunner(storeFactory: { EventKitReminderStore() })
        let outcome = runner.execute(input)
        FileHandle.standardOutput.write(outcome.data)
        FileHandle.standardOutput.write(Data([0x0A]))
        if !outcome.succeeded {
            exit(1)
        }
    }
}

private func readStandardInput() -> Data {
    let readLimit = maxWireRequestBytes + 1
    var input = Data()
    input.reserveCapacity(readLimit)

    while input.count < readLimit {
        do {
            guard let chunk = try FileHandle.standardInput.read(upToCount: readLimit - input.count),
                  !chunk.isEmpty else {
                break
            }
            input.append(chunk)
        } catch {
            // Route read failures through the runner's invalid-request response;
            // never execute a partially read request against EventKit.
            return Data()
        }
    }
    return input
}
