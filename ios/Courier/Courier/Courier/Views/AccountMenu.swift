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
            AccountAvatar(account: authManager.activeAccount, size: 30)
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
                 ? "This device stops getting notifications for this account. Your other accounts stay signed in."
                 : "This device stops getting notifications. Other devices you're signed in on keep theirs.")
        }
    }
}

/// An account's profile picture in a circle, or a person symbol when there
/// is none or it hasn't loaded.
struct AccountAvatar: View {
    let account: Account?
    var size: CGFloat = 30

    var body: some View {
        Group {
            if let url = account?.avatarURL {
                AsyncImage(url: url) { phase in
                    if let image = phase.image {
                        image.resizable().scaledToFill()
                    } else {
                        placeholder
                    }
                }
            } else {
                placeholder
            }
        }
        .frame(width: size, height: size)
        .clipShape(Circle())
        .accessibilityHidden(true)
    }

    private var placeholder: some View {
        Image(systemName: "person.crop.circle.fill")
            .resizable()
            .scaledToFit()
            .foregroundStyle(Color.accentColor)
    }
}
