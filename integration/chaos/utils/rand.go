/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package utils

import (
	"math/rand/v2"
	"time"
)

type Weighted[T any] struct {
	Item   T
	Weight int
}

func RandomPick[T any](items []T) T {
	return items[rand.N(len(items))]
}

func RandomPickWeighted[T any](items []Weighted[T]) T {
	total := 0
	for _, item := range items {
		total += item.Weight
	}
	n := rand.N(total)
	for _, item := range items {
		if n < item.Weight {
			return item.Item
		}
		n -= item.Weight
	}
	return items[len(items)-1].Item
}

func RandomDuration(low, high time.Duration) time.Duration {
	return low + rand.N(high-low)
}
