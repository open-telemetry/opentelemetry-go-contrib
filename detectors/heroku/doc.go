// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

/*
Package heroku provides a [resource.Detector] which supports detecting
attributes specific to Heroku dynos.

The detector reads the environment variables Heroku sets on a dyno when the
[Dyno Metadata] feature is enabled. A process is considered to be running on
Heroku when HEROKU_APP_ID or HEROKU_DYNO_ID is set to a non-empty value;
otherwise an empty resource is returned. Empty environment variables are
treated as unset.

According to semantic conventions for [cloud], [heroku] and [service]
attributes, the following attributes are detected:

  - cloud.provider (always "heroku" when running on Heroku)
  - heroku.app.id (from HEROKU_APP_ID)
  - service.instance.id (from HEROKU_DYNO_ID)
  - service.name (from HEROKU_APP_NAME)
  - service.version (from HEROKU_RELEASE_VERSION)
  - heroku.release.creation_timestamp (from HEROKU_RELEASE_CREATED_AT)
  - heroku.release.commit (from HEROKU_SLUG_COMMIT)

If either HEROKU_APP_ID or HEROKU_DYNO_ID is missing, the detected attributes
are returned together with an error wrapping [resource.ErrPartialResource].
The remaining attributes are best effort: when their environment variable is
not set they are omitted without making the resource partial.

[Dyno Metadata]: https://devcenter.heroku.com/articles/dyno-metadata
[cloud]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/resource/cloud.md
[heroku]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/resource/cloud-provider/heroku.md
[service]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/resource/service.md
*/
package heroku
