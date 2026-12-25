package AppCommon

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/tauruscorpius/appcommon/ApiService"
	"github.com/tauruscorpius/appcommon/CAManager"
	"github.com/tauruscorpius/appcommon/ExitHandler"
	"github.com/tauruscorpius/appcommon/Log"
	"github.com/tauruscorpius/appcommon/Lookup"
	"github.com/tauruscorpius/appcommon/Lookup/LookupArgs"
	"github.com/tauruscorpius/appcommon/Lookup/LookupConsts"
	"github.com/tauruscorpius/appcommon/Lookup/LookupDS"
	"github.com/tauruscorpius/appcommon/Lookup/LookupHook"
	"github.com/tauruscorpius/appcommon/Utility/Perf"
	"github.com/tauruscorpius/appcommon/Utility/Stack"
)

var (
	caManagerMu     sync.RWMutex
	caManagerCert   *CAManager.CAManagerCertificate
	caManagerCancel context.CancelFunc
)

// GetCAManagerCertificate returns the active CA Manager certificate manager,
// or nil if CA Manager is not enabled.
func GetCAManagerCertificate() *CAManager.CAManagerCertificate {
	caManagerMu.RLock()
	defer caManagerMu.RUnlock()
	return caManagerCert
}

func resetCAManagerCertificate() {
	caManagerMu.Lock()
	cancel := caManagerCancel
	caManagerCancel = nil
	caManagerCert = nil
	caManagerMu.Unlock()
	if cancel != nil {
		cancel()
	}
	ApiService.GetAppService().SetCertificateProvider(nil)
}

// hooks check
// set loglevel
// cache refresh
// update notify
// ... (Service's)

func ParseArgs() bool {
	lookUpArgs := LookupArgs.GetLookupAppArgs()
	return lookUpArgs.ProcessAppArgs()
}

func BootInit(nodeType LookupConsts.ServiceNodeType, rollingLogConfig ...interface{}) bool {
	lookUpClient := Lookup.GetNodeLookupClient()
	lookUpArgs := LookupArgs.GetLookupAppArgs()

	lookUpArgs.SetServiceNodeType(nodeType)
	defaultLogKey := string(nodeType) + "." + lookUpArgs.Identifier

	var (
		logCfg *Log.RollingLogConfig
		caCfg  *CAManager.CAManagerConfig
		badOpt interface{}
	)
	for _, opt := range rollingLogConfig {
		if opt == nil {
			continue
		}
		switch v := opt.(type) {
		case *Log.RollingLogConfig:
			if v != nil {
				cfg := *v
				logCfg = &cfg
			}
		case Log.RollingLogConfig:
			cfg := v
			logCfg = &cfg
		case *CAManager.CAManagerConfig:
			if v != nil {
				cfg := *v
				caCfg = &cfg
			}
		case CAManager.CAManagerConfig:
			cfg := v
			caCfg = &cfg
		default:
			badOpt = opt
		}
	}

	if logCfg != nil {
		cfg := *logCfg
		if cfg.LogKey == "" {
			cfg.LogKey = defaultLogKey
		}
		Log.SetOutputWithConfig(cfg)
	} else {
		Log.SetOutput(defaultLogKey)
	}

	if badOpt != nil {
		Log.Errorf("unsupported BootInit config type: %T\n", badOpt)
		return false
	}

	if err := Perf.EnableSignalPProf(); err != nil {
		Log.Warnf("local signal pprof unavailable: %v\n", err)
	}

	// Max P
	Log.Criticalf("Number of cpu num[%v] \n", runtime.NumCPU())
	runtime.GOMAXPROCS(runtime.NumCPU())

	resetCAManagerCertificate()
	if caCfg != nil && caCfg.Enabled {
		cfg := *caCfg
		if strings.TrimSpace(cfg.Host) == "" && len(cfg.SANs) == 0 && lookUpArgs.ServerHost != "" {
			if host, _, err := net.SplitHostPort(lookUpArgs.ServerHost); err == nil && host != "" {
				cfg.Host = host
			}
		}
		if strings.TrimSpace(cfg.InstanceID) == "" {
			cfg.InstanceID = CAManager.DefaultInstanceID(string(nodeType), lookUpArgs.Identifier)
		}
		if strings.TrimSpace(cfg.StateFile) == "" && strings.TrimSpace(cfg.Dir) == "" {
			baseDir := os.Getenv("HOME")
			if baseDir == "" {
				if userCfgDir, err := os.UserConfigDir(); err == nil {
					baseDir = userCfgDir
				}
			}
			if baseDir != "" {
				cfg.Dir = filepath.Join(baseDir, "etc", "ca-manager", cfg.InstanceID)
			}
		}

		parentCtx := ExitHandler.GetExitFuncChain().AppContext
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		caCtx, caCancel := context.WithCancel(parentCtx)
		cert, err := CAManager.OpenCAManagerCertificate(caCtx, cfg)
		if err != nil {
			caCancel()
			Log.Errorf("CA Manager certificate init failed: %v\n", err)
			return false
		}

		caManagerMu.Lock()
		caManagerCert = cert
		caManagerCancel = caCancel
		caManagerMu.Unlock()

		ApiService.GetAppService().SetCertificateProvider(cert)
		go cert.RunRenewal(caCtx)
	} else if caCfg != nil {
		Log.Infof("CA Manager config provided with Enabled=false, using default TLS certificate\n")
	}

	// client init
	if suc := lookUpClient.Init(lookUpArgs.NodeType, lookUpArgs.Identifier, lookUpArgs.NodeLookup); !suc {
		resetCAManagerCertificate()
		return false
	}

	return true
}

func AppInit(svcMapping []ApiService.PathMapping) bool {
	// set loglevel
	lookupEvent := LookupHook.GetEventRequest()
	lookupEvent.RegisterHook(string(LookupHook.NodeSetLogLevel),
		func(args []string) bool {
			if args != nil && len(args) == 1 {
				logLevel, err := strconv.Atoi(args[0])
				if err != nil {
					Log.Errorf("invalid log level [%v]\n", args[0])
					return false
				}
				Log.Criticalf("Set Loglevel : %d\n", logLevel)
				Log.SetLogLevel(logLevel)
				return true
			}
			Log.Errorf("invalid set log level args [%+v]\n", args)
			return false
		})

	// dump app stack
	lookupEvent.RegisterHook(string(LookupHook.NodeDumpAppStack),
		func(args []string) bool {
			lookupArgs := LookupArgs.GetLookupAppArgs()
			app := lookupArgs.AppName + "." + lookupArgs.Identifier
			r := Stack.DumpAppStack(app, false)
			Log.Criticalf("Dump App Stack result : %v\n", r)
			return false
		})

	lookUpClient := Lookup.GetNodeLookupClient()

	// update notify
	lookupEvent.RegisterHook(string(LookupHook.NodeUpdatedNotify),
		func([]string) bool { lookUpClient.RpcNodeUpdated(); return true })

	lookUpClient.SetEventRequestHook(LookupHook.GetEventRequest().EventRequest)
	ApiService.GetAppService().MergeMapping(lookUpClient.CreateMuxForLookup())
	ApiService.GetAppService().MergeMapping(svcMapping)

	lookUpArs := LookupArgs.GetLookupAppArgs()
	httpApiStart := ApiService.GetAppService().StartHttpApi(lookUpArs.ServerHost, lookUpArs.BindAddrAny)

	// register nodes
	lookUpDs := lookUpClient.GetDataStore()
	regNodes := []LookupDS.ServiceNode{
		{Uid: lookUpDs.GetAppUid(), NodeType: lookUpDs.GetNodeType(), ApiRoot: lookUpArs.ServerHost},
	}

	// client register and updated
	if suc := lookUpClient.CreateClientUpdateHook(regNodes); !suc {
		return false
	}
	if err := httpApiStart.Check(); err != nil {
		Log.Errorf("Start Http API failed, error : %v\n", err)
		return false
	}

	return true
}
