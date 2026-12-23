package main

// WorkBuddy 规范规则定义
// 依据 https://open.workbuddy.cn/docs/connector

func workbuddyRules() *specRules {
	return &specRules{
		DisplayName:      "WorkBuddy",
		LocaleSuffix:     "_zh",
		MinVersionField:  "minWorkbuddyVersion",
		MaxVersionField:  "maxWorkbuddyVersion",
		AllowedTypes:     []string{"mcp", "cli"},
		AllowedAuthModes: []string{"server-side", "token"},
		// WorkBuddy 不强制 Server key / 目录名等于 source（仅建议）
		ServerKeyMustEqualSource: false,
		DirMustEqualSource:       false,
		ForbidUnknownFields:      false,
		FeatureMinVersions: map[string]string{
			"cli.type":                "4.20.0",
			"server-side":             "4.20.0",
			"cli.unAuth":              "4.20.0",
			"cli.runtime":             "4.22.0",
			"cli.env":                 "4.22.0",
			"cli.authWaitForExit":     "4.22.0",
			"cli.authQrModal":         "4.22.0",
			"cli.authSuppressBrowser": "4.22.8",
			"mcp.cwd":                 "4.22.15",
			"mcp.disabledTools":       "4.22.15",
			"token":                   "4.23.0",
			"meta.name_zh":            "4.24.0",
			"meta.examples":           "4.24.0",
			"cli.statusMatchJson":     "4.24.0",
			"cli.versionCheck":        "4.24.0",
			"cli.authMultiStep":       "4.24.0",
			"server_auth":             "4.24.0",
			"cli.authDeviceFlow":      "5.0.0",
			"cli.python":              "5.0.0",
			"mcp.runtime":             "5.0.0",
			"meta.name_map":           "5.2.0",
		},
		StrictFeatures: map[string]bool{
			"token":                   true,
			"server_auth":             true,
			"cli.runtime":             true,
			"cli.python":              true,
			"cli.authDeviceFlow":      true,
			"cli.authMultiStep":       true,
			"cli.versionCheck":        true,
			"cli.statusMatchJson":     true,
			"cli.authSuppressBrowser": true,
			"mcp.runtime":             true,
			"meta.name_map":           true,
		},
	}
}
