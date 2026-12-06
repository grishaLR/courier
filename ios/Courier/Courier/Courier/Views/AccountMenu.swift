import SwiftUI

/// The toolbar menu for accounts: switch between the ones signed in, add
/// another, or sign out of the active one. Pushes arrive for all of them;
/// the active one is what the inbox and preferences show.
struct AccountMenu: View {
    @EnvironmentObject var authManager: AuthManager
    @State private var showAddAccount = false
    @State private var showSignOutConfirm = false

    var body: some View {
        Menu {
            Section("Accounts") {
                ForEach(authManager.accounts) { account in
                    Button {
                        Task { await authManager.switchTo(did: account.did) }
                    } label: {
                        if account.did == authManager.did {
                            Label("@\(account.handle)", systemImage: "checkmark")
                        } else {
                            Text("@\(account.handle)")
                        }
                    }
                }
                Button {
                    showAddAccount = true
                } label: {
                    Label("Add Account", systemImage: "plus")
                }
            }
            Section {
                Button(role: .destructive) {
                    showSignOutConfirm = true
                } label: {
                    Label("Sign Out of @\(authManager.handle ?? "")", systemImage: "rectangle.portrait.and.arrow.right")
                }
            }
        } label: {
            Image(systemName: authManager.accounts.count > 1 ? "person.2.circle" : "person.crop.circle")
        }
        .accessibilityLabel("Accounts")
        .sheet(isPresented: $showAddAccount) {
            OnboardingView(addingAccount: true) {
                showAddAccount = false
            }
        }
        .confirmationDialog(
            "Sign out of @\(authManager.handle ?? "")?",
            isPresented: $showSignOutConfirm,
            titleVisibility: .visible
        ) {
            Button("Sign Out", role: .destructive) {
                Task { await authManager.signOut() }
            }
        } message: {
            Text(authManager.accounts.count > 1
                 ? "You'll stop getting notifications for this account. Your other accounts stay signed in."
                 : "You'll stop getting notifications.")
        }
    }
}
