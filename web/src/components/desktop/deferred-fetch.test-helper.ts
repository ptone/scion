/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/** A fetch double whose replies the test releases one at a time, in any order. */

import { vi } from 'vitest';

export interface PendingRequest {
  method: string;
  url: string;
  body: unknown;
  reply: (status: number, body?: unknown) => void;
  fail: () => void;
}

export function deferredFetch(): { requests: PendingRequest[] } {
  const requests: PendingRequest[] = [];
  vi.spyOn(globalThis, 'fetch').mockImplementation(
    (input, init) =>
      new Promise<Response>((resolve, reject) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        requests.push({
          method: init?.method ?? 'GET',
          url,
          body: typeof init?.body === 'string' ? JSON.parse(init.body) : undefined,
          reply: (status, body) =>
            resolve(
              new Response(JSON.stringify(body ?? {}), {
                status,
                headers: { 'Content-Type': 'application/json' },
              })
            ),
          fail: () => reject(new TypeError('network down')),
        });
      })
  );
  return { requests };
}

/** Lets released replies run through their continuations. */
export async function settle(): Promise<void> {
  for (let i = 0; i < 5; i++) await new Promise((resolve) => setTimeout(resolve, 0));
}
