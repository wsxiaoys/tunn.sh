import Flutter
import UIKit

class SceneDelegate: FlutterSceneDelegate {
    private var privacyOverlay: UIView?

    override func scene(
        _ scene: UIScene,
        willConnectTo session: UISceneSession,
        options connectionOptions: UIScene.ConnectionOptions
    ) {
        super.scene(scene, willConnectTo: session, options: connectionOptions)
        for context in connectionOptions.urlContexts {
            (UIApplication.shared.delegate as? AppDelegate)?.handleDeepLink(context.url)
        }
        for activity in connectionOptions.userActivities {
            (UIApplication.shared.delegate as? AppDelegate)?.handleUserActivity(activity)
        }
    }

    override func scene(_ scene: UIScene, openURLContexts URLContexts: Set<UIOpenURLContext>) {
        super.scene(scene, openURLContexts: URLContexts)
        for context in URLContexts {
            (UIApplication.shared.delegate as? AppDelegate)?.handleDeepLink(context.url)
        }
    }

    override func scene(_ scene: UIScene, continue userActivity: NSUserActivity) {
        super.scene(scene, continue: userActivity)
        (UIApplication.shared.delegate as? AppDelegate)?.handleUserActivity(userActivity)
    }

    override func sceneWillResignActive(_ scene: UIScene) {
        super.sceneWillResignActive(scene)
        guard let windowScene = scene as? UIWindowScene,
              let window = windowScene.windows.first(where: { $0.isKeyWindow })
                  ?? windowScene.windows.first
        else { return }

        if privacyOverlay != nil { return }

        // Match LaunchScreen.storyboard (#161616 canvas, #E4E4E4 34pt boldSystem
        // centred wordmark) so the launch -> Face ID resign-active handoff and
        // app-switcher snapshot show one surface with no size or colour jump.
        let overlay = UIView(frame: window.bounds)
        overlay.autoresizingMask = [.flexibleWidth, .flexibleHeight]
        overlay.backgroundColor = UIColor(
            red: 22.0 / 255.0,
            green: 22.0 / 255.0,
            blue: 22.0 / 255.0,
            alpha: 1.0
        )

        let label = UILabel()
        label.text = "tunn.sh"
        label.textColor = UIColor(
            red: 228.0 / 255.0,
            green: 228.0 / 255.0,
            blue: 228.0 / 255.0,
            alpha: 1.0
        )
        label.font = UIFont.boldSystemFont(ofSize: 34)
        label.translatesAutoresizingMaskIntoConstraints = false
        overlay.addSubview(label)
        NSLayoutConstraint.activate([
            label.centerXAnchor.constraint(equalTo: overlay.centerXAnchor),
            label.centerYAnchor.constraint(equalTo: overlay.centerYAnchor),
        ])

        window.addSubview(overlay)
        privacyOverlay = overlay
    }

    override func sceneDidBecomeActive(_ scene: UIScene) {
        super.sceneDidBecomeActive(scene)
        privacyOverlay?.removeFromSuperview()
        privacyOverlay = nil
        (UIApplication.shared.delegate as? AppDelegate)?.handleSceneDidBecomeActive()
    }

    override func sceneDidEnterBackground(_ scene: UIScene) {
        super.sceneDidEnterBackground(scene)
        (UIApplication.shared.delegate as? AppDelegate)?.handleSceneDidEnterBackground()
    }

    override func sceneWillEnterForeground(_ scene: UIScene) {
        super.sceneWillEnterForeground(scene)
        (UIApplication.shared.delegate as? AppDelegate)?.handleSceneWillEnterForeground()
    }
}
