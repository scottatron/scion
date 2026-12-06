// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package commands

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/handlers"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
)

// gitHubAuthActivityReporter reports github_auth_required to the local
// status file and the Hub, and on an empty activity clears it again (only
// when it is still the current activity, so a hook's newer activity wins).
func gitHubAuthActivityReporter(hubClient *hub.Client, statusHandler *handlers.StatusHandler) hub.ActivityReporter {
	return func(ctx context.Context, activity state.Activity, message string) {
		if activity == "" {
			replaced, err := statusHandler.ReplaceActivityIf(state.ActivityGitHubAuthRequired, state.ActivityIdle)
			if err != nil {
				log.Error("Failed to clear github_auth_required activity: %v", err)
			}
			if !replaced {
				return
			}
			_ = statusHandler.SetMessage("")
			if err := hubClient.ReportState(ctx, state.PhaseRunning, state.ActivityIdle, ""); err != nil {
				log.Error("Failed to report GitHub reconnect: %v", err)
			}
			return
		}
		if err := statusHandler.UpdatePhaseAndMessage(state.PhaseRunning, activity, message); err != nil {
			log.Error("Failed to record %s activity: %v", activity, err)
		}
		if err := hubClient.ReportState(ctx, state.PhaseRunning, activity, message); err != nil {
			log.Error("Failed to report %s activity: %v", activity, err)
		}
	}
}
