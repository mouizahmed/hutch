// What the console knows of each provider's S3 API, to fill in and explain the
// set-up form. Names are the ones GET /v1/bucket answers with. A provider is
// named only if its docs say it has the conditional writes and deletes setup
// tries.
export interface BucketProvider {
  name: string;
  /** Prefilled, and sent as it is when there is no field for it. */
  region: string;
  regionField?: { label: string; placeholder: string; hint: string };
  /** The field for its address. AWS needs none. */
  endpoint?: { placeholder: string; hint: string };
  /** Where its access keys are made and revoked. */
  keys?: string;
}

const aws: BucketProvider = {
  name: "AWS S3",
  region: "us-east-1",
  regionField: { label: "Region", placeholder: "eu-central-1", hint: "The bucket's region." },
  keys: "https://docs.aws.amazon.com/IAM/latest/UserGuide/access-key-self-managed.html",
};

const other: BucketProvider = {
  name: "S3-compatible",
  region: "us-east-1",
  regionField: { label: "Region", placeholder: "us-east-1", hint: "If your server has none, leave us-east-1." },
  endpoint: { placeholder: "https://host:port", hint: "It must support conditional writes (If-None-Match) and deletes (If-Match)." },
};

export const bucketProviders: readonly BucketProvider[] = [
  aws,
  {
    name: "Cloudflare R2",
    region: "auto",
    endpoint: {
      placeholder: "https://<account-id>.r2.cloudflarestorage.com",
      hint: "R2 shows it as the S3 API address. An EU bucket's has .eu before .r2.",
    },
    keys: "https://dash.cloudflare.com/?to=/:account/r2/overview",
  },
  other,
];

/** The provider of that name; any other is just S3-compatible. */
export function bucketProvider(name: string | undefined): BucketProvider {
  return bucketProviders.find((p) => p.name === name) ?? other;
}

export interface BucketForm {
  region: string;
  endpoint: string;
  name: string;
  accessKey: string;
  secretKey: string;
}

/** The bucket as PUT /v1/bucket takes it. */
export function bucketConfig(p: BucketProvider, f: BucketForm) {
  const region = p.regionField ? f.region.trim() : p.region;
  const endpoint = p.endpoint ? f.endpoint.trim() : "";
  return { endpoint, region, name: f.name.trim(), access_key: f.accessKey.trim(), secret_key: f.secretKey.trim() };
}

/** Why a new passphrase can't be used, or nothing. */
export function passphraseProblem(passphrase: string, again: string): string | undefined {
  if (passphrase.length < 12) return "The passphrase needs at least 12 characters.";
  if (passphrase !== again) return "The two passphrases don't match. Type them both again.";
  return undefined;
}
