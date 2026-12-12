import AppKit
import Foundation

struct PromptArguments {
    let processor: String
    let config: String
    let recording: String
    let sobesTechReceipt: String?

    static func parse(_ values: [String]) -> PromptArguments? {
        var parsed: [String: String] = [:]
        var index = 0
        while index < values.count {
            let key = values[index]
            guard ["--processor", "--config", "--recording", "--sobestech-receipt"].contains(key), index + 1 < values.count else {
                return nil
            }
            parsed[key] = values[index + 1]
            index += 2
        }
        guard
            let processor = parsed["--processor"], FileManager.default.isExecutableFile(atPath: processor),
            let config = parsed["--config"], FileManager.default.fileExists(atPath: config),
            let recording = parsed["--recording"], FileManager.default.fileExists(atPath: recording)
        else {
            return nil
        }
        return PromptArguments(
            processor: processor,
            config: config,
            recording: recording,
            sobesTechReceipt: parsed["--sobestech-receipt"]
        )
    }
}

func fail(_ message: String) -> Never {
    FileHandle.standardError.write(Data((message + "\n").utf8))
    exit(1)
}

func showError(_ message: String) {
    let alert = NSAlert()
    alert.alertStyle = .critical
    alert.messageText = "Не удалось поставить запись в обработку"
    alert.informativeText = message
    alert.addButton(withTitle: "Закрыть")
    alert.runModal()
}

guard let arguments = PromptArguments.parse(Array(CommandLine.arguments.dropFirst())) else {
    fail("usage: obs-interview-prompt --processor PATH --config PATH --recording PATH [--sobestech-receipt ID]")
}

let application = NSApplication.shared
application.setActivationPolicy(.accessory)
application.finishLaunching()
application.activate(ignoringOtherApps: true)

let isSobesTech = arguments.sobesTechReceipt != nil
let deleteSource = NSButton(checkboxWithTitle: "Удалить оригинал в СобесТех после проверки результата", target: nil, action: nil)
deleteSource.state = .on
let mergeAudio = NSButton(checkboxWithTitle: isSobesTech ? "Свести аудиодорожки в одну" : "Свести звук в одну дорожку при сжатии", target: nil, action: nil)
mergeAudio.state = .off

let alert = NSAlert()
alert.alertStyle = .informational
alert.messageText = isSobesTech ? "Обработать запись?" : "Что сохранить вместе с расшифровкой?"
alert.informativeText = URL(fileURLWithPath: arguments.recording).lastPathComponent
if isSobesTech {
    let choices = NSStackView(views: [deleteSource, mergeAudio])
    choices.orientation = .vertical
    choices.alignment = .leading
    choices.spacing = 8
    choices.frame = NSRect(x: 0, y: 0, width: 430, height: 48)
    alert.accessoryView = choices
} else {
    alert.icon = NSImage(systemSymbolName: "video.fill", accessibilityDescription: "Запись OBS")
    alert.informativeText += """


    Сжатое видео – оригинал останется на месте.

    Снимки – без звука. Проверяем экран каждые 10 секунд, при резкой смене – чаще. После проверки результата оригинал попадёт в Корзину.
    """
    mergeAudio.sizeToFit()
    alert.accessoryView = mergeAudio
}
alert.addButton(withTitle: isSobesTech ? "Сжать и расшифровать" : "Сохранить сжатое видео")
if !isSobesTech {
    let frames = alert.addButton(withTitle: "Снимки вместо видео")
    frames.hasDestructiveAction = true
}
let skip = alert.addButton(withTitle: "Оставить без обработки")
skip.keyEquivalent = "\u{1b}"

let response = alert.runModal()
let framesAndTranscript = !isSobesTech && response == .alertSecondButtonReturn
guard response == .alertFirstButtonReturn || framesAndTranscript else {
    if isSobesTech {
        do {
            try FileManager.default.removeItem(atPath: arguments.recording)
        } catch {
            showError("Не удалось удалить временную копию: \(error.localizedDescription)")
            exit(1)
        }
    }
    exit(0)
}

let task = Process()
let errorPipe = Pipe()
task.executableURL = URL(fileURLWithPath: arguments.processor)
let options = framesAndTranscript ? ["--frames-and-transcript"] : [
    "--delete-source=\(isSobesTech && deleteSource.state == .on)",
    "--audio-mode=\(mergeAudio.state == .on ? "merge" : "preserve")",
]
if let receipt = arguments.sobesTechReceipt {
    task.arguments = ["enqueue-sobestech", "--config", arguments.config] + options + [receipt, arguments.recording]
} else {
    task.arguments = ["enqueue", "--config", arguments.config] + options + [arguments.recording]
}
task.standardError = errorPipe

do {
    try task.run()
    // Drain while the worker runs: a full stderr pipe would block its exit.
    let payload = errorPipe.fileHandleForReading.readDataToEndOfFile()
    task.waitUntilExit()
    guard task.terminationStatus == 0 else {
        let detail = String(data: payload, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines)
        showError(detail?.isEmpty == false ? detail! : "Обработчик завершился с кодом \(task.terminationStatus).")
        exit(1)
    }
} catch {
    showError(error.localizedDescription)
    exit(1)
}
