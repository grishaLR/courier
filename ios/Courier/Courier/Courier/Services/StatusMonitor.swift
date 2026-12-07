import Foundation

/// Keeps the server's status fresh while the app is open, for the outage
/// banner and the status screen.
@MainActor
final class StatusMonitor: ObservableObject {
    static let shared = StatusMonitor()

    @Published private(set) var status: ServiceStatus?
    /// The status couldn't be fetched: Courier itself may be unreachable.
    @Published private(set) var unreachable = false
    /// When this device last got an answer, by its own clock (the server's
    /// checkedAt can't be compared with a phone's clock that's off).
    @Published private(set) var receivedAt: Date?
    /// The last answer is recent enough to show its banner. Re-checked on
    /// every poll, so a banner goes away even while no answer arrives.
    @Published private(set) var fresh = false

    /// A status older than this says nothing about now: its banner is hidden.
    private static let staleAfter: TimeInterval = 5 * 60

    private var loop: Task<Void, Never>?

    /// Polls every minute until stop.
    func start() {
        guard loop == nil else { return }
        loop = Task { [weak self] in
            while !Task.isCancelled {
                await self?.refresh()
                self?.recheckFresh()
                try? await Task.sleep(for: .seconds(60))
            }
        }
    }

    func stop() {
        loop?.cancel()
        loop = nil
    }

    func refresh() async {
        do {
            status = try await APIClient.shared.getStatus()
            receivedAt = Date()
            fresh = true
            unreachable = false
        } catch let error as URLError where Self.offlineCodes.contains(error.code) {
            // This device is offline: that's not Courier's problem, and
            // the system already shows it.
            unreachable = false
        } catch APIError.httpError(let code) where code < 500 {
            // A server without /status (an older deploy): no news.
            unreachable = false
        } catch {
            // One failed poll could be a blip; only say Courier is
            // unreachable if the last good answer is also old.
            if let received = receivedAt, Date().timeIntervalSince(received) < 180 { return }
            unreachable = true
        }
    }

    private static let offlineCodes: Set<URLError.Code> = [
        .notConnectedToInternet, .networkConnectionLost, .dataNotAllowed, .internationalRoamingOff,
    ]

    private func recheckFresh() {
        fresh = receivedAt.map { Date().timeIntervalSince($0) < Self.staleAfter } ?? false
    }

    func update(_ newStatus: ServiceStatus) {
        status = newStatus
        receivedAt = Date()
        fresh = true
        unreachable = false
    }

    /// The sentence to show at the top of the inbox, if any.
    var bannerText: String? {
        if unreachable { return "Can't reach Courier right now. Notifications may be delayed." }
        guard fresh else { return nil }
        return status?.hasBanner == true ? status?.banner : nil
    }
}
