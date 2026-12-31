// What the console knows of each provider's S3 API, to fill in and explain the
// set-up form. Names are the ones GET /v1/bucket answers with.
export interface BucketProvider {
  name: string;
  /** Prefilled, and sent as it is when there is no field for it. */
  region: string;
  regionField?: { label: string; placeholder: string; hint: string };
  /** A URL made from the region, or typed. AWS needs none. */
  endpoint?: ((region: string) => string) | { placeholder: string; hint: string };
  /** Where its access keys are made and revoked. */
  keys?: string;
}

const aws: BucketProvider = {
  name: "AWS S3",
  region: "us-east-1",
  regionField: { label: "Region", placeholder: "eu-central-1", hint: "The bucket's region." },
  keys: "https://docs.aws.amazon.com/IAM/latest/UserGuide/access-key-self-managed.html",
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
  {
    name: "Backblaze B2",
    region: "",
    regionField: { label: "Region", placeholder: "us-west-004", hint: "The middle of the bucket's endpoint. The master application key doesn't work." },
    endpoint: (region) => `https://s3.${region}.backblazeb2.com`,
    keys: "https://www.backblaze.com/docs/cloud-storage-create-and-manage-app-keys",
  },
  {
    name: "Hetzner Object Storage",
    region: "fsn1",
    regionField: { label: "Location", placeholder: "fsn1", hint: "Where the bucket is: fsn1, nbg1 or hel1." },
    endpoint: (region) => `https://${region}.your-objectstorage.com`,
    keys: "https://docs.hetzner.com/storage/object-storage/getting-started/generating-s3-keys/",
  },
  {
    name: "S3-compatible",
    region: "us-east-1",
    regionField: { label: "Region", placeholder: "us-east-1", hint: "If your server has none, leave us-east-1." },
    endpoint: { placeholder: "https://host:port", hint: "The address of its S3 API." },
  },
];

/** The provider of that name, else the first. */
export function bucketProvider(name: string | undefined): BucketProvider {
  return bucketProviders.find((p) => p.name === name) ?? aws;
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
  const endpoint = typeof p.endpoint === "function" ? p.endpoint(region) : p.endpoint ? f.endpoint.trim() : "";
  return { endpoint, region, name: f.name.trim(), access_key: f.accessKey.trim(), secret_key: f.secretKey.trim() };
}

/** Why a new passphrase can't be used, or nothing. */
export function passphraseProblem(passphrase: string, again: string): string | undefined {
  if (passphrase.length < 12) return "The passphrase needs at least 12 characters.";
  if (passphrase !== again) return "The two passphrases don't match. Type them both again.";
  return undefined;
}
