package commands

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"

	"github.com/ssvlabs/ssv-oracle/api"
	"github.com/ssvlabs/ssv-oracle/contract"
	"github.com/ssvlabs/ssv-oracle/eth/beacon"
	"github.com/ssvlabs/ssv-oracle/eth/execution"
	"github.com/ssvlabs/ssv-oracle/eth/syncer"
	"github.com/ssvlabs/ssv-oracle/logger"
	"github.com/ssvlabs/ssv-oracle/observability"
	"github.com/ssvlabs/ssv-oracle/oracle"
	"github.com/ssvlabs/ssv-oracle/storage"
	"github.com/ssvlabs/ssv-oracle/updater"
	"github.com/ssvlabs/ssv-oracle/wallet"
)

var (
	configPath  string
	freshStart  bool
	withUpdater bool
)

var runCmd = &cobra.Command{
	Use:   "run",
	Short: "Start the oracle service",
	Long: `Start the SSV oracle service and begin monitoring cluster effective balances.

Use --updater flag to also run the cluster updater, which listens for
committed roots and updates cluster balances on-chain using merkle proofs.`,
	RunE: run,
}

func init() {
	runCmd.Flags().StringVarP(&configPath, "config", "c", "config.yaml", "Path to configuration file")
	runCmd.Flags().BoolVar(&freshStart, "fresh", false, "Start fresh: clear all database state")
	runCmd.Flags().BoolVar(&withUpdater, "updater", false, "Enable the cluster updater")
}

func run(cmd *cobra.Command, _ []string) error {
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := loadConfig(configPath, withUpdater)
	if err != nil {
		return err
	}

	logger.Init(cfg.LogLevel)

	metricsShutdown, err := observability.Setup()
	if err != nil {
		return fmt.Errorf("setup metrics: %w", err)
	}
	defer func() { _ = metricsShutdown(context.Background()) }()

	signer, err := wallet.NewSigner(&cfg.Wallet)
	if err != nil {
		return fmt.Errorf("create signer: %w", err)
	}
	defer func() { _ = signer.Close() }()

	startupFields := []any{
		"version", Version,
		"updater", withUpdater,
		"DBPath", cfg.DBPath,
		"apiAddress", cfg.APIAddress,
		"metricsAddress", cfg.MetricsAddress,
		"ethRPC", cfg.EthRPC,
		"beaconURL", cfg.BeaconURL,
		"contract", cfg.SSVContract,
		"viewsContract", cfg.SSVViewsContract,
		"signerAddress", signer.Address().Hex(),
	}
	if withUpdater {
		startupFields = append(startupFields,
			"ethWSRPC", cfg.EthWSRPC,
			"mevRPCs", cfg.getMEVRPCs(),
		)
	}
	logger.Infow("SSV Oracle starting", startupFields...)

	store, err := storage.New(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("create storage: %w", err)
	}
	defer func() { _ = store.Close() }()

	if freshStart {
		if err := store.ClearAllState(ctx); err != nil {
			return fmt.Errorf("clear database: %w", err)
		}
	}

	execClient, err := execution.New(ctx, execution.ClientConfig{
		URL:          cfg.EthRPC,
		MaxBatchSize: cfg.MaxSyncBatchSize,
	})
	if err != nil {
		return fmt.Errorf("create execution client: %w", err)
	}
	defer execClient.Close()

	chainID, err := validateChainID(ctx, store, execClient)
	if err != nil {
		return err
	}

	beaconClient, err := beacon.New(ctx, beacon.ClientConfig{
		URL:             cfg.BeaconURL,
		ExecutionClient: execClient,
	})
	if err != nil {
		return fmt.Errorf("create beacon client: %w", err)
	}

	eventSyncer := syncer.New(syncer.Config{
		ExecutionClient: execClient,
		Storage:         store,
		SSVContract:     common.HexToAddress(cfg.SSVContract),
	})

	contractCfg := &contract.Config{
		RPCURL:               cfg.EthRPC,
		ContractAddress:      cfg.SSVContract,
		ViewsContractAddress: cfg.SSVViewsContract,
		ChainID:              chainID,
		Signer:               signer,
		TxPolicy:             &cfg.TxPolicy,
	}

	if withUpdater {
		contractCfg.WSRPCURL = cfg.EthWSRPC
		contractCfg.MEVRPCs = cfg.getMEVRPCs()
	} else if len(cfg.getMEVRPCs()) > 0 {
		logger.Warnw("mev_rpcs configured but --updater not set, ignoring")
	}

	ethClient, err := contract.NewClient(contractCfg)
	if err != nil {
		return fmt.Errorf("create contract client: %w", err)
	}
	defer ethClient.Close()

	err = runServices(ctx, cfg, store, ethClient, eventSyncer, beaconClient)
	if err != nil && !errors.Is(err, context.Canceled) {
		logger.Errorw("Shutdown complete", "error", err)
		return err
	}

	return nil
}

func validateChainID(ctx context.Context, store *storage.Storage, execClient *execution.Client) (*big.Int, error) {
	chainID, err := execClient.GetChainID(ctx)
	if err != nil {
		return nil, fmt.Errorf("get chain ID: %w", err)
	}
	logger.Infow("Connected to chain", "chainID", chainID)

	dbChainID, err := store.GetChainID(ctx)
	if err != nil {
		return nil, fmt.Errorf("get chain ID from database: %w", err)
	}

	if dbChainID == nil {
		if err := store.SetChainID(ctx, chainID.Uint64()); err != nil {
			return nil, fmt.Errorf("store chain ID: %w", err)
		}
		return chainID, nil
	}

	if *dbChainID != chainID.Uint64() {
		return nil, fmt.Errorf("chain ID mismatch: database=%d, RPC=%d (use --fresh)", *dbChainID, chainID)
	}

	return chainID, nil
}

func runServices(
	ctx context.Context,
	cfg *config,
	store *storage.Storage,
	ethClient *contract.Client,
	eventSyncer *syncer.EventSyncer,
	beaconClient *beacon.Client,
) error {
	g, gCtx := errgroup.WithContext(ctx)

	g.Go(func() error {
		return runMetricsServer(gCtx, cfg.MetricsAddress)
	})

	apiServer := api.New(store, cfg.APIAddress)
	g.Go(func() error {
		return apiServer.Run(gCtx)
	})

	g.Go(func() error {
		if err := eventSyncer.SyncToFinalized(gCtx, cfg.SSVContractDeployBlock); err != nil {
			return fmt.Errorf("initial sync: %w", err)
		}

		oracleInstance := oracle.New(&oracle.Config{
			Storage:        store,
			ContractClient: ethClient,
			Syncer:         eventSyncer,
			BeaconClient:   beaconClient,
			Schedule:       cfg.Schedule,
		})
		g.Go(func() error {
			return oracleInstance.Run(gCtx)
		})

		if withUpdater {
			updaterInstance := updater.New(&updater.Config{
				Storage:        store,
				ContractClient: ethClient,
				Syncer:         eventSyncer,
			})
			g.Go(func() error {
				return updaterInstance.Run(gCtx)
			})
		}

		return nil
	})

	return g.Wait()
}

func runMetricsServer(ctx context.Context, addr string) error {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(
		prometheus.DefaultGatherer,
		promhttp.HandlerOpts{EnableOpenMetrics: true},
	))

	srv := &http.Server{
		Addr:         addr,
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Infow("Metrics server starting", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return ctx.Err()
	case err := <-errCh:
		return fmt.Errorf("metrics server: %w", err)
	}
}
