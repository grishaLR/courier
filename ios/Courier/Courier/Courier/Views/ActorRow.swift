import SwiftUI

/// An account: its picture, name and handle.
struct ActorRow: View {
    let actor: ActorResult

    var body: some View {
        HStack(spacing: 10) {
            AsyncImage(url: actor.avatar.flatMap { URL(string: $0) }) { image in
                image.resizable().scaledToFill()
            } placeholder: {
                Circle().fill(.quaternary)
            }
            .frame(width: 32, height: 32)
            .clipShape(Circle())

            VStack(alignment: .leading, spacing: 1) {
                if let displayName = actor.displayName, !displayName.isEmpty {
                    Text(displayName)
                        .font(.subheadline.bold())
                        .foregroundStyle(.primary)
                }
                Text("@\(actor.handle)")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            Spacer()
        }
    }
}
