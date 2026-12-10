import AppKit
import Foundation

struct PromptArguments {
    let processor: String
    let config: String
    let recording: String
    let deleteSourceDefault: Bool
    let sobesTechReceipt: String?

    static func parse(_ values: [String]) -> PromptArguments? {
        var parsed: [String: String] = [:]
        var index = 0
        while index < values.count {
            let key = values[index]
            guard ["--processor", "--config", "--recording", "--delete-source-default", "--sobestech-receipt"].contains(key), index + 1 < values.count else {
                return nil
            }
            parsed[key] = values[index + 1]
            index += 2
        }
        guard
            let processor = parsed["--processor"], FileManager.default.isExecutableFile(atPath: processor),
            let config = parsed["--config"], FileManager.default.fileExists(atPath: config),
            let recording = parsed["--recording"], FileManager.default.fileExists(atPath: recording),
            let deleteValue = parsed["--delete-source-default"],
            let deleteSourceDefault = Bool(deleteValue)
        else {
            return nil
        }
        return PromptArguments(
            processor: processor,
            config: config,
            recording: recording,
            deleteSourceDefault: deleteSourceDefault,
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
    fail("usage: obs-interview-prompt --processor PATH --config PATH --recording PATH --delete-source-default true|false [--sobestech-receipt ID]")
}

let application = NSApplication.shared
application.setActivationPolicy(.accessory)
application.finishLaunching()
application.activate(ignoringOtherApps: true)

let isSobesTech = arguments.sobesTechReceipt != nil
let deleteSource = NSButton(checkboxWithTitle: isSobesTech
    ? "Удалить оригинал в СобесТех после проверки результата"
    : "Удалить исходник после успешной проверки", target: nil, action: nil)
deleteSource.state = isSobesTech || arguments.deleteSourceDefault ? .on : .off
let mergeAudio = NSButton(checkboxWithTitle: "Свести аудиодорожки в одну", target: nil, action: nil)
mergeAudio.state = .off

let choices = NSStackView(views: [deleteSource, mergeAudio])
choices.orientation = .vertical
choices.alignment = .leading
choices.spacing = 8
choices.frame = NSRect(x: 0, y: 0, width: 430, height: 48)

let alert = NSAlert()
alert.alertStyle = .informational
alert.messageText = "Обработать запись?"
alert.informativeText = URL(fileURLWithPath: arguments.recording).lastPathComponent
if !isSobesTech {
    alert.informativeText += "\n«Только расшифровка» сохранит текст, возможно с пометками о непроверенных участках, а запись после сохранения переместит в Корзину."
}
alert.accessoryView = choices
alert.addButton(withTitle: "Сжать и расшифровать")
let skip = alert.addButton(withTitle: "Оставить без обработки")
skip.keyEquivalent = "\u{1b}"
if !isSobesTech {
    alert.addButton(withTitle: "Только расшифровка")
    alert.addButton(withTitle: "Кадры и расшифровка")
}

let response = alert.runModal()
let transcriptOnly = !isSobesTech && response == .alertThirdButtonReturn
let framesAndTranscript = !isSobesTech && response == NSApplication.ModalResponse(rawValue: 1003)
guard response == .alertFirstButtonReturn || transcriptOnly || framesAndTranscript else {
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

var frameInterval = 10
if framesAndTranscript {
    let intervalAlert = NSAlert()
    intervalAlert.messageText = "Как часто проверять изображение?"
    intervalAlert.informativeText = "Вместо видео сохранятся отдельные кадры и расшифровка. Неподвижное изображение не дублируется, а при сильной смене кадр может сохраниться раньше. Звук и движение воспроизвести нельзя. После проверки исходная запись будет перемещена в Корзину."
    intervalAlert.addButton(withTitle: "Проверять раз в 10 секунд")
    intervalAlert.addButton(withTitle: "Проверять раз в 30 секунд")
    let cancel = intervalAlert.addButton(withTitle: "Отмена")
    cancel.keyEquivalent = "\u{1b}"
    let intervalResponse = intervalAlert.runModal()
    if intervalResponse == .alertSecondButtonReturn {
        frameInterval = 30
    } else if intervalResponse != .alertFirstButtonReturn {
        exit(0)
    }
}

let task = Process()
let errorPipe = Pipe()
task.executableURL = URL(fileURLWithPath: arguments.processor)
let options = framesAndTranscript ? ["--frames-and-transcript", "--frame-interval=\(frameInterval)"] : transcriptOnly ? ["--transcript-only"] : [
    "--delete-source=\(deleteSource.state == .on)",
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
    task.waitUntilExit()
    guard task.terminationStatus == 0 else {
        let payload = errorPipe.fileHandleForReading.readDataToEndOfFile()
        let detail = String(data: payload, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines)
        showError(detail?.isEmpty == false ? detail! : "Обработчик завершился с кодом \(task.terminationStatus).")
        exit(1)
    }
} catch {
    showError(error.localizedDescription)
    exit(1)
}
