import SwiftUI

/// "Report a concern": sends a report to Courier without leaving the app
/// (Google Play's child safety standards ask for this). The report reaches
/// the people who run Courier at once.
struct ReportConcernView: View {
    @Environment(\.dismiss) private var dismiss
    /// Empty until chosen: a missed default would send a bug report as a
    /// child safety one, the reports that most need to be right.
    @State private var category = ""
    @State private var subject = ""
    @State private var text = ""
    @State private var sending = false
    @State private var sent = false
    @State private var error: String?

    private static let categories: [(id: String, label: String)] = [
        ("child_safety", "Child safety"),
        ("abuse", "Abuse or harassment"),
        ("spam", "Spam"),
        ("bug", "Something isn't working"),
        ("other", "Something else"),
    ]

    private var canSend: Bool {
        !sending && !category.isEmpty && !(subject.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            && text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
    }

    var body: some View {
        NavigationStack {
            Group {
                if sent {
                    ContentUnavailableView {
                        Label("Report sent", systemImage: "checkmark.circle")
                    } description: {
                        Text("Thank you. The people who run Courier have it now and will look at it as soon as they can.")
                    } actions: {
                        Button("Done") { dismiss() }
                    }
                } else {
                    form
                }
            }
            .navigationTitle("Report a Concern")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                if !sent {
                    ToolbarItem(placement: .cancellationAction) {
                        Button("Cancel") { dismiss() }
                    }
                    ToolbarItem(placement: .confirmationAction) {
                        if sending {
                            ProgressView()
                        } else {
                            Button("Send") { Task { await send() } }
                                .disabled(!canSend)
                        }
                    }
                }
            }
        }
    }

    private var form: some View {
        Form {
            Section {
                Picker("About", selection: $category) {
                    Text("Choose…").tag("")
                    ForEach(Self.categories, id: \.id) { Text($0.label).tag($0.id) }
                }
            }
            Section {
                TextField("Link to the post or account (optional)", text: $subject)
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
                    .keyboardType(.URL)
                TextField("What's wrong?", text: $text, axis: .vertical)
                    .lineLimit(4...10)
            } footer: {
                Text(category == "child_safety"
                     ? "Don't include the material itself, only a link to it. Please also report it in the app where it was posted. If a child is in danger, contact your local emergency services."
                     : "Your report goes to the people who run Courier, with your account so they can follow up.")
            }
            if let error {
                Section {
                    Text(error).foregroundStyle(.red)
                }
            }
        }
    }

    private func send() async {
        sending = true
        defer { sending = false }
        error = nil
        do {
            try await APIClient.shared.sendReport(category: category, subject: subject, text: text)
            sent = true
        } catch APIError.httpError(429) {
            error = "You've sent a lot of reports in the last hour. Please try again later."
        } catch APIError.httpError(401) {
            error = "Your session has expired. Sign out and sign in again, then send your report."
        } catch {
            self.error = "Your report wasn't sent. Check your connection and try again."
        }
    }
}
