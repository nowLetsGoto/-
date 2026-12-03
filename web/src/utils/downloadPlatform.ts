/**
 * 职责：识别移动设备平台，并为公开下载页选出同环境的对应平台包。
 * 输入：浏览器设备描述、按发布时间倒序的公开版本、目标平台与环境、可选版本号。
 * 输出：设备平台或 null，以及匹配的公开版本或 undefined。
 * 边界：纯函数；不读浏览器全局、不请求接口、不生成 URL，不跨环境兜底。
 */
import type { Environment, Platform, PublicBuildVersion } from '../api/builds';

/** 判断是否鸿蒙设备（含旧版 HarmonyOS 与 HarmonyOS NEXT）。 */
export function isHarmonyDevice(userAgent: string): boolean {
  return /HarmonyOS|OpenHarmony/i.test(userAgent);
}

export function detectDevicePlatform(
  userAgent: string,
  browserPlatform: string,
  maxTouchPoints: number,
): Platform | null {
  // HarmonyOS NEXT 已移除 Android 兼容层，只能装 HAP；旧版 HarmonyOS（4.x 及更早）
  // 仍能装 APK，不能因为 UA 里带 HarmonyOS 就把它当成 NEXT。
  //
  // NEXT 的 ArkWeb UA 形如：OpenHarmony 5.0 ... ArkWeb/x.y.z
  // 旧版/EMUI 的 UA 通常只有 HarmonyOS 4.1 或 Android，没有 OpenHarmony 5+。
  const nextVersion = userAgent.match(/(?:OpenHarmony|HarmonyOS)\s+(\d+(?:\.\d+)?)/i);
  if (nextVersion) {
    return Number(nextVersion[1]) >= 5 ? 'harmony' : 'android';
  }
  if (/OpenHarmony|HarmonyOS\s*NEXT/i.test(userAgent)) return 'harmony';
  if (/HarmonyOS/i.test(userAgent)) return 'android';
  if (
    /iPhone|iPad|iPod/i.test(userAgent) ||
    (browserPlatform === 'MacIntel' && maxTouchPoints > 1)
  ) {
    return 'ios';
  }
  return /Android/i.test(userAgent) ? 'android' : null;
}

export function findPlatformVersion(
  versions: readonly PublicBuildVersion[],
  platform: Platform,
  environment: Environment,
  version?: string,
): PublicBuildVersion | undefined {
  const candidates = versions.filter(
    (item) => item.platform === platform && item.environment === environment,
  );
  return candidates.find((item) => item.version === version) ?? candidates[0];
}
