import SwiftUI

/// The expanded part of an inbox row: their words and media, then what
/// they reacted to. Falls back to the row's own full text when the server
/// has nothing more (or predates "see more").
struct NotificationDetailsView: View {
    let notification: CourierNotification
    let details: NotificationDetails
    var onOpenImage: (MediaItem) -> Void = { _ in }
    var onOpenVideo: () -> Void = {}

    private var bothHaveMedia: Bool {
        !(details.theirs?.items.isEmpty ?? true) && !(details.subject?.items.isEmpty ?? true)
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            if details.isEmpty {
                fallback
            }
            if let theirs = details.theirs {
                side(theirs, label: bothHaveMedia ? "Theirs" : nil, context: false)
            }
            if let subject = details.subject {
                side(subject, label: bothHaveMedia ? "Yours" : nil, context: details.theirs != nil)
            }
            if details.theirs?.missing == true || details.subject?.missing == true {
                Text("Some of this couldn't load. Try again later.")
                    .font(.caption2)
                    .foregroundStyle(Color("SecondaryText"))
            }
        }
    }

    /// Nothing from the server: the row's own text, unclipped.
    @ViewBuilder private var fallback: some View {
        if let text = notification.subjectText, !text.isEmpty {
            Text(text).font(.footnote)
        }
        if let context = notification.contextText, !context.isEmpty {
            Text("↳ " + context)
                .font(.caption)
                .foregroundStyle(Color("SecondaryText"))
        }
    }

    @ViewBuilder
    private func side(_ side: DetailSide, label: String?, context: Bool) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            if let text = side.text, !text.isEmpty {
                Text(context ? "↳ " + text : text)
                    .font(context ? .caption : .footnote)
                    .foregroundStyle(context ? Color("SecondaryText") : Color.primary)
                    .fixedSize(horizontal: false, vertical: true)
                    .textSelection(.enabled)
            }
            if !side.items.isEmpty {
                if let label {
                    Text(label)
                        .font(.caption2.weight(.semibold))
                        .foregroundStyle(Color("SecondaryText"))
                }
                MediaGrid(items: side.items, more: side.more, onOpenImage: onOpenImage, onOpenVideo: onOpenVideo)
            }
        }
    }
}

/// One image large at its own shape; two to four as square tiles; "+N" on
/// the last when there are more.
struct MediaGrid: View {
    let items: [MediaItem]
    let more: Int
    var onOpenImage: (MediaItem) -> Void
    var onOpenVideo: () -> Void

    var body: some View {
        if items.count == 1, let item = items.first {
            tile(item, more: more)
                .aspectRatio(min(max(item.aspectRatio?.value ?? 1, 0.6), 2), contentMode: .fit)
                .frame(maxWidth: .infinity, maxHeight: 320, alignment: .leading)
        } else {
            LazyVGrid(columns: [GridItem(.flexible(), spacing: 4), GridItem(.flexible(), spacing: 4)], spacing: 4) {
                ForEach(Array(items.enumerated()), id: \.offset) { i, item in
                    tile(item, more: i == items.count - 1 ? more : 0)
                        .aspectRatio(1, contentMode: .fit)
                }
            }
        }
    }

    private func tile(_ item: MediaItem, more: Int) -> some View {
        Button {
            item.isVideo ? onOpenVideo() : onOpenImage(item)
        } label: {
            ZStack {
                Rectangle().fill(Color("SecondaryText").opacity(0.15))
                if let thumb = item.thumb, let url = URL(string: thumb) {
                    AsyncImage(url: url) { image in
                        image.resizable().scaledToFill()
                    } placeholder: {
                        ProgressView().controlSize(.small)
                    }
                }
                if item.isVideo {
                    Image(systemName: "play.circle.fill")
                        .font(.largeTitle)
                        .foregroundStyle(.white.opacity(0.9))
                        .shadow(radius: 3)
                }
                if more > 0 {
                    Text("+\(more)")
                        .font(.caption.weight(.bold))
                        .foregroundStyle(.white)
                        .padding(.horizontal, 7)
                        .padding(.vertical, 3)
                        .background(.black.opacity(0.6), in: Capsule())
                        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .bottomTrailing)
                        .padding(6)
                }
            }
            .clipShape(RoundedRectangle(cornerRadius: 10))
            .contentShape(RoundedRectangle(cornerRadius: 10))
        }
        .buttonStyle(.plain)
        .accessibilityLabel(item.isVideo ? "Video" : (item.alt?.isEmpty == false ? item.alt! : "Image"))
    }
}

/// A full-size image and its description.
struct ImageViewer: View {
    let item: MediaItem
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            VStack(spacing: 12) {
                Spacer(minLength: 0)
                if let full = item.full ?? item.thumb, let url = URL(string: full) {
                    AsyncImage(url: url) { image in
                        image.resizable().scaledToFit()
                    } placeholder: {
                        ProgressView()
                    }
                }
                Spacer(minLength: 0)
                if let alt = item.alt, !alt.isEmpty {
                    Text(alt)
                        .font(.footnote)
                        .foregroundStyle(.white.opacity(0.85))
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding()
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .background(Color.black)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Done") { dismiss() }
                }
            }
            .toolbarBackground(.black, for: .navigationBar)
        }
    }
}
