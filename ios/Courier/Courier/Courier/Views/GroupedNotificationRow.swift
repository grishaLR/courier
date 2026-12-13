import SwiftUI

/// Several notifications that say the same kind of thing, as one row:
/// "Alice and 2 others liked your post · 1 repost", their avatars, and the
/// post. "see more" lists everyone in it.
struct GroupedNotificationRow: View {
    let entry: InboxEntry
    var expanded = false
    var onToggleMore: () -> Void = {}
    /// Opens someone in it: their profile.
    var onOpenPerson: (CourierNotification) -> Void = { _ in }

    private var newest: CourierNotification { entry.newest }

    var body: some View {
        HStack(alignment: .top, spacing: 12) {
            AppIcon(notification: newest)

            VStack(alignment: .leading, spacing: 3) {
                (
                    Text(Image(systemName: entry.mainType.iconName)).foregroundColor(entry.mainType.color).font(.caption) +
                    Text(" ") +
                    Text(entry.who).bold() +
                    Text(" " + entry.action).foregroundColor(.secondary)
                )
                    .font(.subheadline)
                    .lineLimit(2)

                AvatarStack(urls: entry.avatars)
                    .padding(.vertical, 2)

                if let text = newest.subjectText, !text.isEmpty {
                    Text(text)
                        .font(.caption)
                        .foregroundStyle(Color("SecondaryText"))
                        .lineLimit(expanded ? nil : 1)
                        .fixedSize(horizontal: false, vertical: expanded)
                }

                if expanded {
                    VStack(alignment: .leading, spacing: 0) {
                        ForEach(entry.members) { member in
                            PersonLine(notification: member) { onOpenPerson(member) }
                        }
                    }
                    .padding(.top, 4)
                    .transition(.opacity)
                }

                // Its own wide, tall target: expanding never opens the post.
                Button(action: onToggleMore) {
                    HStack(spacing: 4) {
                        Text(expanded ? "show less" : "see all \(entry.members.count)")
                        Image(systemName: expanded ? "chevron.up" : "chevron.down")
                            .font(.caption2.weight(.semibold))
                    }
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(Color.accentColor)
                    .frame(maxWidth: .infinity, minHeight: 44, alignment: .leading)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.borderless)
                .padding(.vertical, -9)
                .accessibilityLabel(expanded ? "Show less" : "See all \(entry.members.count)")
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .padding(.vertical, 2)
    }
}

/// Up to five avatars, overlapping, then "+N".
struct AvatarStack: View {
    let urls: [URL]
    private let size: CGFloat = 22
    private let shown = 5

    var body: some View {
        if !urls.isEmpty {
            HStack(spacing: 6) {
                HStack(spacing: -size * 0.3) {
                    ForEach(Array(urls.prefix(shown).enumerated()), id: \.offset) { _, url in
                        AsyncImage(url: url) { image in
                            image.resizable().scaledToFill()
                        } placeholder: {
                            Circle().fill(Color("SecondaryText").opacity(0.2))
                        }
                        .frame(width: size, height: size)
                        .clipShape(Circle())
                        .overlay(Circle().stroke(Color("BackgroundColor"), lineWidth: 1.5))
                    }
                }
                if urls.count > shown {
                    Text("+\(urls.count - shown)")
                        .font(.caption2.weight(.semibold))
                        .foregroundStyle(Color("SecondaryText"))
                }
            }
            .accessibilityHidden(true)
        }
    }
}

/// One person in an open group: who, and what they did.
private struct PersonLine: View {
    let notification: CourierNotification
    let onOpen: () -> Void

    var body: some View {
        Button(action: onOpen) {
            HStack(spacing: 8) {
                AsyncImage(url: notification.fromAvatar.flatMap(URL.init(string:))) { image in
                    image.resizable().scaledToFill()
                } placeholder: {
                    Circle().fill(Color("SecondaryText").opacity(0.2))
                }
                .frame(width: 28, height: 28)
                .clipShape(Circle())

                VStack(alignment: .leading, spacing: 0) {
                    Text(notification.displayName)
                        .font(.footnote.weight(.semibold))
                        .lineLimit(1)
                    if let handle = notification.fromHandle, !handle.isEmpty {
                        Text("@" + handle)
                            .font(.caption2)
                            .foregroundStyle(Color("SecondaryText"))
                            .lineLimit(1)
                    }
                }
                Spacer(minLength: 4)
                Image(systemName: notification.type.iconName)
                    .font(.caption)
                    .foregroundStyle(notification.type.color)
                    .accessibilityLabel(notification.type.displayName)
            }
            .frame(minHeight: 44)
            .contentShape(Rectangle())
        }
        .buttonStyle(.borderless) // its own tap, not the row's
    }
}
