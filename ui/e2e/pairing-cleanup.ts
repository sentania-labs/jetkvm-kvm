// What the enrollment-by-address spec undoes on the device. Somebody else can use the device
// while it runs, so it undoes only what still is its own: the code it got, the address of its
// own test cloud, and the CA it made.

export const TEST_CA_NAME = "JetKVM pairing test CA";

export interface OwnPairing {
  // The code of the pairing the spec started, once it knows it.
  code?: string;
  // The address of the test cloud, once a pairing with it was asked for.
  cloudUrl?: string;
  before: { url: string; appUrl: string };
}

export interface DeviceNow {
  pairing: { status: string; code?: string };
  enrollment: { status: string; byPairing?: boolean };
  cloud: { url: string };
  extraCA: { certificates: { subject: string }[] };
}

export interface CleanupCall {
  method: string;
  params?: Record<string, unknown>;
}

export function pairingCleanup(own: OwnPairing, now: DeviceNow): CleanupCall[] {
  const calls: CleanupCall[] = [];
  if (own.code && now.pairing.code === own.code) {
    calls.push({ method: "cancelCloudPairing" });
  }
  if (own.cloudUrl && now.cloud.url === own.cloudUrl) {
    if (now.enrollment.status === "pending" && now.enrollment.byPairing) {
      calls.push({ method: "cancelCloudEnrollment" });
    }
    calls.push({
      method: "setCloudUrl",
      params: { apiUrl: own.before.url, appUrl: own.before.appUrl },
    });
  }
  const certificates = now.extraCA.certificates;
  if (own.cloudUrl && certificates.length === 1 && certificates[0].subject.includes(TEST_CA_NAME)) {
    calls.push({ method: "removeExtraCA" });
  }
  return calls;
}
