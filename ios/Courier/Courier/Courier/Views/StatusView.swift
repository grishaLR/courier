import SwiftUI

/// Every connection and service Courier relies on, what each does, and
/// whether it's working; plus a test notification.
struct StatusView: View {
    @EnvironmentObject var monitor: StatusMonitor
    @Environment(\.dismiss) private var dismiss

    @State private var testing = false
    @State private var testMessage: String?
    @State private var testSent = false

    var body: some View {
        NavigationStack {
            List {
                Section {
                    summary
                }
                .listRowBackground(Color("CardColor"))

                Section {
                    Button {
                        Task { await sendTest() }
                    } label: {
                        HStack {
                            Label("Send a test notification", systemImage: "bell.badge")
                            Spacer()
                            if testing { ProgressView() }
                        }
                    }
                    .disabled(testing)
                    if let testMessage {
                        Label(testMessage, systemImage: testSent ? "checkmark.circle.fill" : "exclamationmark.triangle.fill")
                            .font(.footnote)
                            .foregroundStyle(testSent ? .green : .orange)
                    }
                } footer: {
                    Text("Sends a notification to this device, so you can check they arrive.")
                }
                .listRowBackground(Color("CardColor"))

                if let components = monitor.status?.components {
                    Section("What Courier relies on") {
                        ForEach(components) { component in
                            ComponentRow(component: component)
                        }
                    }
                    .listRowBackground(Color("CardColor"))
                }
            }
            .listStyle(.insetGrouped)
            .scrollContentBackground(.hidden)
            .background(Color("BackgroundColor"))
            .navigationTitle("Service status")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) {
                    Button("Done") { dismiss() }
                }
            }
            .refreshable { await monitor.refresh() }
            .task { await monitor.refresh() }
        }
    }

    @ViewBuilder
    private var summary: some View {
        let (icon, tint, title, text) = summaryContent
        HStack(alignment: .top, spacing: 12) {
            Image(systemName: icon)
                .font(.title2)
                .foregroundStyle(tint)
            VStack(alignment: .leading, spacing: 4) {
                Text(title).font(.headline)
                Text(text).font(.subheadline).foregroundStyle(.secondary)
                if let checked = monitor.status?.checkedAt {
                    Text("Checked \(checked.formatted(.relative(presentation: .named)))")
                        .font(.caption)
                        .foregroundStyle(.tertiary)
                }
            }
        }
        .padding(.vertical, 4)
        .accessibilityElement(children: .combine)
    }

    private var summaryContent: (String, Color, String, String) {
        if monitor.unreachable {
            return ("wifi.exclamationmark", .orange, "Can't reach Courier",
                    "Either this device is offline or Courier is down. Notifications may be delayed.")
        }
        guard let status = monitor.status else {
            return ("hourglass", .secondary, "Checking…", "")
        }
        // The overall state covers delivery only; a service that adds names
        // or previews can be down while notifications still arrive on time.
        let someDown = status.components.contains { $0.state != "ok" }
        switch status.state {
        case "ok" where someDown:
            return ("exclamationmark.triangle.fill", .orange, "Notifications are arriving",
                    "Some may be missing names or previews for now.")
        case "ok":
            return ("checkmark.circle.fill", .green, "Everything's working",
                    "Notifications are arriving as they happen.")
        case "down":
            return ("xmark.octagon.fill", .red, "Notifications are delayed", status.banner ?? "")
        default:
            if status.hasBanner {
                return ("exclamationmark.triangle.fill", .orange, "Notifications may be late", status.banner ?? "")
            }
            return ("arrow.triangle.2.circlepath", .orange, "Reconnecting",
                    "Nothing is lost: anything missed is replayed when the connection is back.")
        }
    }

    private func sendTest() async {
        testing = true
        defer { testing = false }
        do {
            let result = try await APIClient.shared.sendTestPush()
            if let status = result.status { monitor.update(status) }
            testSent = result.sent
            if result.sent {
                testMessage = monitor.bannerText.map { "Sent. There's a problem right now, so it may arrive late: \($0)" }
                    ?? "Sent. It should arrive in a few seconds."
            } else {
                testMessage = result.error ?? "It couldn't be sent."
            }
        } catch {
            testSent = false
            testMessage = "Couldn't reach Courier to send it. Check your connection and try again."
        }
    }
}

private struct ComponentRow: View {
    let component: ServiceStatus.Component

    var body: some View {
        HStack(alignment: .top, spacing: 12) {
            Circle()
                .fill(color)
                .frame(width: 10, height: 10)
                .padding(.top, 5)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 3) {
                HStack {
                    Text(component.name).font(.subheadline.weight(.semibold))
                    Spacer()
                    Text(label).font(.caption).foregroundStyle(color)
                }
                Text(component.role).font(.footnote).foregroundStyle(.secondary)
                if let detail = component.detail, !detail.isEmpty {
                    Text(detail).font(.footnote)
                }
            }
        }
        .padding(.vertical, 2)
        .accessibilityElement(children: .combine)
    }

    private var color: Color {
        switch component.state {
        case "ok": return .green
        case "down": return .red
        default: return .orange
        }
    }

    private var label: String {
        switch component.state {
        case "ok": return "Working"
        case "down": return "Down"
        default: return "Degraded"
        }
    }
}

/// One line at the top of the inbox while notifications may be delayed.
/// Offers to check for activity missed while Courier wasn't listening, or
/// says what catch-up found.
struct MissedActivityBanner: View {
    let window: CatchupWindow
    let checking: Bool
    let note: String?
    let onCheck: () -> Void
    let onDismiss: () -> Void

    private var text: String {
        if let note { return note }
        if window.done && window.found > 0 {
            let n = window.found == 1 ? "1 notification" : "\(window.found) notifications"
            return "Added \(n) from while Courier wasn't listening (\(window.rangeText))."
        }
        return "Courier wasn't listening \(window.rangeText). You may have missed some activity."
    }

    var body: some View {
        HStack(alignment: .top, spacing: 10) {
            Image(systemName: "clock.arrow.circlepath")
                .foregroundStyle(Color.accentColor)
            VStack(alignment: .leading, spacing: 6) {
                Text(text)
                    .font(.footnote)
                    .multilineTextAlignment(.leading)
                if !window.done {
                    Button(action: onCheck) {
                        if checking {
                            HStack(spacing: 4) {
                                ProgressView().controlSize(.mini)
                                Text("Checking…")
                            }
                        } else {
                            Text("Check for missed activity")
                        }
                    }
                    .font(.footnote.weight(.semibold))
                    .buttonStyle(.borderless)
                    .disabled(checking)
                }
            }
            Spacer(minLength: 0)
            Button(action: onDismiss) {
                Image(systemName: "xmark")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.secondary)
            }
            .buttonStyle(.borderless)
            .accessibilityLabel("Dismiss")
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 10)
        .background(Color.accentColor.opacity(0.10))
    }
}

struct OutageBanner: View {
    let text: String
    let onTap: () -> Void

    var body: some View {
        Button(action: onTap) {
            HStack(alignment: .top, spacing: 10) {
                Image(systemName: "exclamationmark.triangle.fill")
                    .foregroundStyle(.orange)
                Text(text)
                    .font(.footnote)
                    .foregroundStyle(.primary)
                    .multilineTextAlignment(.leading)
                Spacer(minLength: 0)
                Image(systemName: "chevron.right")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.tertiary)
            }
            .padding(.horizontal, 14)
            .padding(.vertical, 10)
            .background(Color.orange.opacity(0.12))
        }
        .buttonStyle(.plain)
        .accessibilityHint("Shows the status of Courier's services")
    }
}

/// A notice above the inbox; see InboxView.noticeArea.
enum InboxNotice: Identifiable {
    case outage(String)
    case missed(CatchupWindow)
    case incomplete(Int)

    var id: String {
        switch self {
        case .outage: return "outage"
        case .missed(let w): return "missed-\(w.id)"
        case .incomplete: return "incomplete"
        }
    }
}

/// Several rows are missing names or previews: offer to load them all.
struct MissingDetailsBanner: View {
    let count: Int
    let loading: Bool
    let onLoad: () -> Void

    var body: some View {
        HStack(alignment: .top, spacing: 10) {
            Image(systemName: "arrow.clockwise")
                .foregroundStyle(Color.accentColor)
            VStack(alignment: .leading, spacing: 6) {
                Text("\(count) notifications are missing names or previews.")
                    .font(.footnote)
                Button(action: onLoad) {
                    if loading {
                        HStack(spacing: 4) {
                            ProgressView().controlSize(.mini)
                            Text("Loading details…")
                        }
                    } else {
                        Text("Load all details")
                    }
                }
                .font(.footnote.weight(.semibold))
                .buttonStyle(.borderless)
                .disabled(loading)
            }
            Spacer(minLength: 0)
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 10)
        .background(Color.accentColor.opacity(0.06))
    }
}
