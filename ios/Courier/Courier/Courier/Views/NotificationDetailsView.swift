import SwiftUI

/// The expanded part of an inbox row: their words and media, then what
/// they reacted to. Falls back to the row's own full text when the server
/// has nothing more (or predates "see more").
struct NotificationDetailsView: View {
    let notification: CourierNotification
    let details: NotificationDetails
    var onOpenImage: (MediaItem) -> Void = { _ in }
    var onOpenVideo: () -> Void = {}
    /// Sides whose sensitive media the person chose to see.
    @State private var revealed: Set<String> = []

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
                if side.sensitive == true && !revealed.contains(side.uri) {
                    SensitiveCover(count: side.mediaCount ?? side.items.count) {
                        withAnimation(.easeInOut(duration: 0.2)) { _ = revealed.insert(side.uri) }
                    }
                } else {
                    MediaGrid(items: side.items, more: side.more, onOpenImage: onOpenImage, onOpenVideo: onOpenVideo)
                }
            }
        }
    }
}

/// Stands in for media labelled adult or graphic: nothing is loaded until
/// the person taps to see it.
struct SensitiveCover: View {
    let count: Int
    let onShow: () -> Void

    var body: some View {
        Button(action: onShow) {
            VStack(spacing: 6) {
                Image(systemName: "eye.slash")
                    .font(.title3)
                Text("Sensitive content")
                    .font(.footnote.weight(.semibold))
                Text(count == 1 ? "Labelled adult or graphic. Tap to show." : "\(count) items labelled adult or graphic. Tap to show.")
                    .font(.caption2)
                    .multilineTextAlignment(.center)
            }
            .foregroundStyle(Color("SecondaryText"))
            .frame(maxWidth: .infinity, minHeight: 120)
            .padding(.horizontal, 12)
            .background(Color("SecondaryText").opacity(0.15), in: RoundedRectangle(cornerRadius: 10))
            .contentShape(RoundedRectangle(cornerRadius: 10))
        }
        .buttonStyle(.plain)
        .accessibilityLabel("Sensitive content. Tap to show.")
    }
}

/// The first image or video, large at its own shape, with "+N" when the
/// post has more: one picture keeps the row short.
struct MediaGrid: View {
    let items: [MediaItem]
    let more: Int
    var onOpenImage: (MediaItem) -> Void
    var onOpenVideo: () -> Void

    var body: some View {
        if let item = items.first {
            tile(item, more: items.count - 1 + more)
                .aspectRatio(min(max(item.aspectRatio?.value ?? 1, 0.6), 2), contentMode: .fit)
                .frame(maxHeight: 320)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    private func tile(_ item: MediaItem, more: Int) -> some View {
        Button {
            item.isVideo ? onOpenVideo() : onOpenImage(item)
        } label: {
            ZStack {
                // The tile takes its size from this shape alone. The photo
                // fills it as an overlay: drawn in the ZStack, a fill image
                // grew the tile to its own size, over the text around it.
                Rectangle().fill(Color("SecondaryText").opacity(0.15))
                    .overlay {
                        if let thumb = item.thumb, let url = URL(string: thumb) {
                            AsyncImage(url: url) { phase in
                                switch phase {
                                case .success(let image):
                                    image.resizable().scaledToFill()
                                case .failure:
                                    Color.clear // the tile's own background
                                default:
                                    ProgressView().controlSize(.small)
                                }
                            }
                        }
                    }
                    .clipped()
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
