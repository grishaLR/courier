#!/usr/bin/env bash
# Writes a google-services.json that satisfies the Google Services Gradle
# plugin without real Firebase credentials. FCM will not work in a build made
# with it; it exists so CI and contributors can compile the app.
set -euo pipefail

out="${1:-app/google-services.json}"

cat > "$out" <<'EOF'
{
  "project_info": {
    "project_number": "000000000000",
    "project_id": "courier-placeholder",
    "storage_bucket": "courier-placeholder.appspot.com"
  },
  "client": [
    {
      "client_info": {
        "mobilesdk_app_id": "1:000000000000:android:0000000000000000",
        "android_client_info": { "package_name": "social.courier.app" }
      },
      "oauth_client": [],
      "api_key": [{ "current_key": "placeholder" }],
      "services": { "appinvite_service": { "other_platform_oauth_client": [] } }
    }
  ],
  "configuration_version": "1"
}
EOF
