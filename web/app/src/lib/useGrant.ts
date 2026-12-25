import { useEffect, useMemo } from "react";
import type { AccessGrant } from "@camhive/api";
import type { Hive } from "./hives";
import { accessRefused, isRefusal, useAccess } from "./access";
import { useCloudReachable } from "./cloud";
import { useSessionAlive, useSessionEnded } from "./eviction";
import { readOffline, useKeepOfflineGrant } from "./offline";
import { localGrant, useLocalSession } from "./localLogin";
import { direct } from "./transport";
import { useTransport } from "./useTransport";

/**
 * The grant a hive page should use: the cloud's online grant, or, when the
 * cloud cannot be reached or refuses a new one for now (429, #189), the
 * stored offline grant (owners), or, when there is no such way in, a local
 * session the owner signed in to on the LAN (#57). When other devices took
 * this one's session, the stored offline grant takes over only while the hive
 * answers on the LAN: the plan limits sessions, not viewing at home (#179).
 * Without a stored grant the hive's own sign-in is the owner's way in there.
 * `evicted`: the session was ended and there is nothing in its place; the
 * page stops its pictures and says so, and asks again by itself.
 * `local` tells pages to use the hive's own signalling and skip cloud-only
 * features; after a refusal the cloud is still there, so the path to the hive
 * decides that, as with an online grant. `localSession`: the grant is a local
 * sign-in; `canSignInLocally`: there is no other way in right now.
 * `accessError` is for the panels of a page. It leaves out a refusal: the page
 * says that once, for all of them, and asks again by itself. `pageError` is what
 * the page says: nothing while the grant at home makes up for the refusal.
 */
export function useGrant(hive: Hive | undefined) {
  const reachable = useCloudReachable();
  const viaCloud = !!hive?.online && reachable;
  const access = useAccess(hive?.id, { enabled: viaCloud });
  const owner = access.data?.role === "owner";
  useKeepOfflineGrant(hive?.id, owner, reachable);
  const ended = useSessionEnded(hive?.id, access) && viaCloud;
  const { refetch } = access;
  useEffect(() => {
    if (ended) void refetch({ cancelRefetch: false }); // after a changed grant, or in a tab that slept, there is a new session to have
  }, [ended, refetch]);
  const { decision } = useTransport(ended ? hive : undefined);
  const endedAtHome = ended && direct(decision);
  const refused = viaCloud && !ended && accessRefused(hive.id) && !(access.data && Date.parse(access.data.expires_at) > Date.now());
  const withoutCloud = !reachable || refused || endedAtHome;
  const stored = useMemo(() => (hive && withoutCloud ? readOffline(hive.id) : null), [hive, withoutCloud]);
  // Whoever spent the limit has often evicted the stored grant's session too; the cloud can still say so.
  const { alive } = useSessionAlive(hive?.id, reachable ? stored?.session_id : undefined);
  const offline = alive === false ? null : stored;
  const signInInstead = refused || (endedAtHome && owner); // the token at hand is good for nothing, and the hive can sign its owner in itself
  const cloudGrant: AccessGrant | undefined = withoutCloud ? (offline ?? (signInInstead ? undefined : access.data)) : access.data;
  const canSignInLocally = (!viaCloud || signInInstead) && !cloudGrant;
  const session = useLocalSession(hive?.id);
  const fromSession = useMemo(() => (hive && session && canSignInLocally ? localGrant(session, hive) : undefined), [hive, session, canSignInLocally]);
  const grant = fromSession ?? cloudGrant;
  const accessError = isRefusal(access.error) ? null : access.error;
  const atHome = endedAtHome && (!!offline || !!fromSession);
  const evicted = ended && !atHome;
  return { grant, local: (!reachable && !!offline) || !!fromSession, localSession: !!fromSession, canSignInLocally, reachable, access, accessError, pageError: atHome ? null : access.error, evicted };
}
