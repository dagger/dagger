import type { float } from "../../../../../api/client.gen.js"
import { func, object } from "../../../../decorators.js"

export enum Arch {
  Arm = "arm64",
  X86 = "x86_64",
}

const ratio = 0.75

const defaults = { arch: Arch.X86 } as const

@object()
export class LockedFunction {
  @func({ cache: "lock" })
  plan(
    packages: string[] = ["curl", "git"],
    arches: Arch[] = [Arch.Arm, defaults.arch],
    weights: float[] = [0.5, ratio, -1],
    ratio_: float = ratio,
    retries: number = 3,
    branch: string | null = null,
  ): string {
    return JSON.stringify([packages, arches, weights, ratio_, retries, branch])
  }
}
