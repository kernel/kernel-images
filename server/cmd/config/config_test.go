package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLoad(t *testing.T) {
	testCases := []struct {
		name    string
		env     map[string]string
		wantErr bool
		wantCfg *Config
	}{
		{
			name: "defaults (no env set)",
			env:  map[string]string{},
			wantCfg: &Config{
				Port:                       10001,
				ProcessOutputMaxBytes:      67108864,
				ProcessOutputTotalMaxBytes: 268435456,
				MetricsPort:                10002,
				FrameRate:                  10,
				DisplayNum:                 1,
				MaxSizeInMB:                500,
				OutputDir:                  ".",
				AudioSource:                "",
				PulseServer:                "",
				PathToFFmpeg:               "ffmpeg",
				DevToolsProxyPort:          9222,
				CrashSignatures:            true,
				ScaleToZeroCooldown:        time.Second,
				ChromeDriverProxyPort:      9224,
				ChromeDriverUpstreamAddr:   "127.0.0.1:9225",
				DevToolsProxyAddr:          "127.0.0.1:9222",
				OTLPPath:                   "/v1/logs",
				OTLPServiceName:            "kernel-browser",
				OTLPMaxQueueSize:           2048,
				OTLPExportInterval:         time.Second,
				OTLPExportTimeout:          30 * time.Second,
				StorageMaxRecords:          200,
				StorageMaxBytes:            786432,
				StorageLinger:              100 * time.Millisecond,
				StorageMaxQueue:            8192,
			},
		},
		{
			name: "custom valid env",
			env: map[string]string{
				"PORT":                           "12345",
				"PROCESS_OUTPUT_DIR":             "/tmp/process-output",
				"PROCESS_OUTPUT_MAX_BYTES":       "1048576",
				"PROCESS_OUTPUT_TOTAL_MAX_BYTES": "4194304",
				"METRICS_PORT":                   "12346",
				"FRAME_RATE":                     "20",
				"DISPLAY_NUM":                    "2",
				"MAX_SIZE_MB":                    "250",
				"OUTPUT_DIR":                     "/tmp",
				"AUDIO_SOURCE":                   "CustomOutput.monitor",
				"PULSE_SERVER":                   "unix:/tmp/pulse/native",
				"FFMPEG_PATH":                    "/usr/local/bin/ffmpeg",
				"DEVTOOLS_PROXY_PORT":            "9876",
				"SCALE_TO_ZERO_COOLDOWN":         "5s",
				"CHROMEDRIVER_PROXY_PORT":        "5432",
				"CHROMEDRIVER_UPSTREAM_ADDR":     "127.0.0.1:9999",
			},
			wantCfg: &Config{
				Port:                       12345,
				ProcessOutputDir:           "/tmp/process-output",
				ProcessOutputMaxBytes:      1048576,
				ProcessOutputTotalMaxBytes: 4194304,
				MetricsPort:                12346,
				FrameRate:                  20,
				DisplayNum:                 2,
				MaxSizeInMB:                250,
				OutputDir:                  "/tmp",
				AudioSource:                "CustomOutput.monitor",
				PulseServer:                "unix:/tmp/pulse/native",
				PathToFFmpeg:               "/usr/local/bin/ffmpeg",
				DevToolsProxyPort:          9876,
				CrashSignatures:            true,
				ScaleToZeroCooldown:        5 * time.Second,
				ChromeDriverProxyPort:      5432,
				ChromeDriverUpstreamAddr:   "127.0.0.1:9999",
				DevToolsProxyAddr:          "127.0.0.1:9876",
				OTLPPath:                   "/v1/logs",
				OTLPServiceName:            "kernel-browser",
				OTLPMaxQueueSize:           2048,
				OTLPExportInterval:         time.Second,
				OTLPExportTimeout:          30 * time.Second,
				StorageMaxRecords:          200,
				StorageMaxBytes:            786432,
				StorageLinger:              100 * time.Millisecond,
				StorageMaxQueue:            8192,
			},
		},
		{
			name: "explicit devtools proxy addr override",
			env: map[string]string{
				"DEVTOOLS_PROXY_PORT": "7777",
				"DEVTOOLS_PROXY_ADDR": "10.0.0.1:1234",
			},
			wantCfg: &Config{
				Port:                       10001,
				ProcessOutputMaxBytes:      67108864,
				ProcessOutputTotalMaxBytes: 268435456,
				MetricsPort:                10002,
				FrameRate:                  10,
				DisplayNum:                 1,
				MaxSizeInMB:                500,
				OutputDir:                  ".",
				AudioSource:                "",
				PulseServer:                "",
				PathToFFmpeg:               "ffmpeg",
				DevToolsProxyPort:          7777,
				CrashSignatures:            true,
				ScaleToZeroCooldown:        time.Second,
				ChromeDriverProxyPort:      9224,
				ChromeDriverUpstreamAddr:   "127.0.0.1:9225",
				DevToolsProxyAddr:          "10.0.0.1:1234",
				OTLPPath:                   "/v1/logs",
				OTLPServiceName:            "kernel-browser",
				OTLPMaxQueueSize:           2048,
				OTLPExportInterval:         time.Second,
				OTLPExportTimeout:          30 * time.Second,
				StorageMaxRecords:          200,
				StorageMaxBytes:            786432,
				StorageLinger:              100 * time.Millisecond,
				StorageMaxQueue:            8192,
			},
		},
		{
			name: "negative display num",
			env: map[string]string{
				"DISPLAY_NUM": "-1",
			},
			wantErr: true,
		},
		{
			name: "frame rate too high",
			env: map[string]string{
				"FRAME_RATE": "1201",
			},
			wantErr: true,
		},
		{
			name: "max size too big",
			env: map[string]string{
				"MAX_SIZE_MB": "10001",
			},
			wantErr: true,
		},
		{
			name: "non-positive otlp queue size",
			env: map[string]string{
				"BTEL_OTLP_MAX_QUEUE_SIZE": "0",
			},
			wantErr: true,
		},
		{
			name: "otlp queue size below the export batch size",
			env: map[string]string{
				"BTEL_OTLP_MAX_QUEUE_SIZE": "100",
			},
			wantErr: true,
		},
		{
			name: "relay storage without a relay host",
			env: map[string]string{
				"BTEL_STORAGE_PATH": "/btel-relay/v1/records",
			},
			wantErr: true,
		},
		{
			name: "relay storage batch over the S2 record limit",
			env: map[string]string{
				"BTEL_OTLP_ENDPOINT":       "169.254.0.1:8443",
				"BTEL_STORAGE_PATH":        "/btel-relay/v1/records",
				"BTEL_STORAGE_MAX_RECORDS": "1001",
			},
			wantErr: true,
		},
		{
			name: "relay storage batch over the S2 byte limit",
			env: map[string]string{
				"BTEL_OTLP_ENDPOINT":     "169.254.0.1:8443",
				"BTEL_STORAGE_PATH":      "/btel-relay/v1/records",
				"BTEL_STORAGE_MAX_BYTES": "1048577",
			},
			wantErr: true,
		},
		{
			name: "relay storage queue smaller than a batch",
			env: map[string]string{
				"BTEL_OTLP_ENDPOINT":     "169.254.0.1:8443",
				"BTEL_STORAGE_PATH":      "/btel-relay/v1/records",
				"BTEL_STORAGE_MAX_QUEUE": "10",
			},
			wantErr: true,
		},
		{
			name: "missing ffmpeg path (set to empty)",
			env: map[string]string{
				"FFMPEG_PATH": "",
			},
			wantErr: true,
		},
		{
			name: "missing output dir (set to empty)",
			env: map[string]string{
				"OUTPUT_DIR": "",
			},
			wantErr: true,
		},
		{
			name: "missing chromedriver upstream addr (set to empty)",
			env: map[string]string{
				"CHROMEDRIVER_UPSTREAM_ADDR": "",
			},
			wantErr: true,
		},
	}

	for idx := range testCases {
		tc := testCases[idx]
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			cfg, err := Load()

			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.NotNil(t, cfg)
				require.Equal(t, tc.wantCfg, cfg)
			}
		})
	}
}
